package activate

import (
	"context"
	"encoding/xml"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	pveTypeAmbiguous   = -1
	libvirtMetadataURI = "https://github.com/noon-at-cgn/geforce-sriov/ns/1"
)

// RunRetype implements `geforce-sriov retype [VF]` and the Proxmox `capkeeper` watch.
//
// With vfFilter non-empty: repairs that single VF (writes type 0 -> expected type, sets
// power/control=on, and re-applies configured vgpu_params such as frame_rate_limiter=0
// and override_bar1_size=1). Refuses if a running VM holds the VF.
//
// With vfFilter empty (capkeeper mode): restores explicit configured VF types
// (type=<id> or vf_types.<bdf>=...) when Proxmox resets a VF to type 0 on VM stop,
// skipping any VF held by a running VM or reserved in pci-id-reservations. On
// type=auto cards, idle type-0 VFs are never pre-typed from stopped Proxmox VM
// configs; per-PF default vgpu_params are injected directly by nvidia-vgpu-vfio.ko
// at VF creation, with a defensive writeVFParams fallback on already-typed VFs.
func RunRetype(ctx context.Context, host sys.Host, cfg config.Config, vfFilter string, out io.Writer) error {
	opts := Options{Out: out, ErrOut: out}.withDefaults()

	if hasKernelSkip(host) {
		return nil
	}
	if vfFilter != "" {
		return repairSingleVF(ctx, host, cfg, vfFilter, opts)
	}
	return runCapkeeper(ctx, host, cfg, opts)
}

func repairSingleVF(ctx context.Context, host sys.Host, cfg config.Config, vfFilter string, opts Options) error {
	vf, err := devices.ParseBDF(vfFilter)
	if err != nil {
		return exitErr(ExitUsage, "invalid VF PCI address %q: %v", vfFilter, err)
	}

	if _, err := host.Stat(rootRel(host, config.ActivatingPath)); err == nil {
		return exitErr(ExitRefused, "an activation is running or incomplete (%s exists); wait for it to finish", config.ActivatingPath)
	}

	pf, err := resolveVFPhysfn(host, vf)
	if err != nil {
		return exitErr(ExitRefused, "%s is not a VF of a GPU on this host", vf)
	}
	if !cfg.HasCard(pf) {
		return exitErr(ExitRefused, "%s belongs to unselected GPU %s", vf, pf)
	}

	// Hard Safety Refusal #3: never reset or retype a VF held by a running VM.
	if active, reason := IsVFActiveInVM(host, vf); active {
		return exitErr(ExitRefused, "refused: %s; stop the VM before retyping", reason)
	}

	if active, _ := host.IsUnitActive(ctx, "nvidia-vgpu-mgr.service"); !active {
		return exitErr(ExitRefused, "nvidia-vgpu-mgr.service is not active; start it before retyping %s", vf)
	}

	vfs := ListVFs(host, pf)
	vfIdx := -1
	for i, cand := range vfs {
		if cand == vf {
			vfIdx = i
			break
		}
	}
	if vfIdx < 0 {
		return exitErr(ExitRefused, "%s is not listed under %s/virtfn*", vf, pf)
	}

	wantType := expectedVFType(cfg, pf, vfIdx)
	if wantType == 0 {
		// Fall back to Proxmox VM mdev= assignment, libvirt <geforce-sriov:vgpu> metadata,
		// or the VF's current non-zero sysfs type.
		pveTypes := scanProxmoxVFTypes(host)
		if t := pveTypes[vf]; t > 0 {
			wantType = t
		} else if lvTypes := scanLibvirtVFTypes(host); lvTypes[vf] > 0 {
			wantType = lvTypes[vf]
		} else {
			wantType = readVFCurrentType(host, vf)
		}
	}
	if wantType == 0 {
		return exitErr(ExitRefused, "%s has no configured or assigned vGPU type to restore", vf)
	}

	curPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type")
	if _, err := host.Stat(curPath); err != nil {
		return exitErr(ExitRefused, "%s/nvidia/current_vgpu_type is missing (is nvidia bound to the VF?)", vf)
	}

	// Force a clean 0 -> wantType cycle to clear stuck VF state.
	if cur := readVFCurrentType(host, vf); cur != 0 {
		opts.logf("%s: resetting current_vgpu_type %d -> 0", vf, cur)
		if err := host.WriteFile(curPath, []byte("0"), 0o644); err != nil {
			return exitErr(ExitFail, "%s: resetting current_vgpu_type to 0 failed: %v", vf, err)
		}
	}

	if err := assignVFType(host, cfg, pf, vf, wantType, opts); err != nil {
		return err
	}
	if err := powerOnVF(host, vf, opts); err != nil {
		return err
	}
	opts.logf("%s: repaired vGPU type %d", vf, wantType)
	return nil
}

func runCapkeeper(ctx context.Context, host sys.Host, cfg config.Config, opts Options) error {
	if !cfg.HasAnyExplicitVFTypes() && !cfg.HasAnyVFParams() {
		return nil
	}
	if _, err := host.Stat(rootRel(host, config.ActivatingPath)); err == nil {
		return nil
	}
	if _, err := host.Stat(rootRel(host, config.PrepareAttemptPath)); err == nil {
		return nil
	}
	if active, _ := host.IsUnitActive(ctx, "nvidia-vgpu-mgr.service"); !active {
		return nil
	}

	for _, pf := range cfg.BDFs {
		params := vfParamsForCard(cfg, pf)
		hasExplicitType := cfg.TypeFor(pf) > 0 || len(cfg.VFTypesFor(pf)) > 0
		if !hasExplicitType && len(params) == 0 {
			continue
		}
		card := InspectCard(host, pf)
		if !card.Present || card.NumVFs < 1 || card.Driver != "nvidia" {
			continue
		}
		vfs := ListVFs(host, pf)

		for idx, vf := range vfs {
			if active, _ := IsVFActiveInVM(host, vf); active {
				continue
			}
			if isPVEReserved(host, vf) {
				continue
			}
			cur := readVFCurrentType(host, vf)
			cfgType := expectedVFType(cfg, pf, idx)

			if cfgType == 0 {
				// On type=auto cards (or trailing VFs beyond vf_types), NEVER pre-type
				// cur == 0 VFs from stopped VM configs; nvidia-vgpu-vfio.ko applies
				// default_vgpu_params automatically at VF creation. Only ensure
				// vgpu_params on already-typed (cur > 0) VFs as a harmless defensive
				// fallback when stock unpatched nvidia-vgpu-vfio.ko is running.
				if cur > 0 && len(params) > 0 {
					if err := writeVFParams(host, vf, params, opts); err != nil {
						opts.warnf("%s: failed to apply vgpu_params: %v", vf, err)
					}
				}
				continue
			}

			if cur == 0 {
				if payload := formatVFParams(params); payload != "" {
					opts.logf("%s: type 0 on card %s; restoring configured type %d and %s", vf, pf, cfgType, payload)
				} else {
					opts.logf("%s: type 0 on card %s; restoring configured type %d", vf, pf, cfgType)
				}
				if err := assignVFType(host, cfg, pf, vf, cfgType, opts); err != nil {
					opts.warnf("%s: failed to restore vGPU type %d: %v", vf, cfgType, err)
					continue
				}
				if err := powerOnVF(host, vf, opts); err != nil {
					opts.warnf("%s: failed to power on VF: %v", vf, err)
					continue
				}
			} else if cur == cfgType && len(params) > 0 {
				if err := writeVFParams(host, vf, params, opts); err != nil {
					opts.warnf("%s: failed to apply vgpu_params: %v", vf, err)
					continue
				}
			}
		}
	}
	return nil
}

func resolveVFPhysfn(host sys.Host, vf devices.BDF) (devices.BDF, error) {
	target, err := host.Readlink(host.SysfsPath("bus", "pci", "devices", vf.String(), "physfn"))
	if err != nil {
		return devices.BDF{}, err
	}
	return devices.ParsePF(filepath.Base(target))
}

// scanProxmoxVFTypes extracts VF -> mdev type ID mappings from /etc/pve/qemu-server/*.conf.
func scanProxmoxVFTypes(host sys.Host) map[devices.BDF]int {
	out := make(map[devices.BDF]int)
	confDir := rootRel(host, "/etc/pve/qemu-server")
	entries, err := host.ReadDir(confDir)
	if err != nil {
		return out
	}
	for _, de := range entries {
		if !strings.HasSuffix(de.Name(), ".conf") {
			continue
		}
		data, err := host.ReadFile(filepath.Join(confDir, de.Name()))
		if err != nil {
			continue
		}
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if !strings.HasPrefix(line, "hostpci") {
				continue
			}
			_, val, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			var vf devices.BDF
			var vfOK bool
			var mdevType int
			for i, tok := range strings.Split(strings.TrimSpace(val), ",") {
				tok = strings.TrimSpace(tok)
				if i == 0 && !strings.Contains(tok, "=") {
					if b, err := devices.ParseBDF(tok); err == nil {
						vf, vfOK = b, true
					}
					continue
				}
				k, v, hasEq := strings.Cut(tok, "=")
				if !hasEq {
					continue
				}
				switch k {
				case "host":
					if b, err := devices.ParseBDF(v); err == nil {
						vf, vfOK = b, true
					}
				case "mdev":
					if strings.HasPrefix(v, "nvidia-") {
						if n, err := strconv.Atoi(strings.TrimPrefix(v, "nvidia-")); err == nil && n > 0 {
							mdevType = n
						}
					}
				}
			}
			if vfOK && mdevType > 0 {
				if existing, exists := out[vf]; !exists {
					out[vf] = mdevType
				} else if existing != mdevType {
					out[vf] = pveTypeAmbiguous
				}
			}
		}
	}
	return out
}

// scanLibvirtVFTypes extracts unambiguous VF -> vGPU type ID mappings from
// `<geforce-sriov:vgpu vf="..." type="..."/>` metadata inside `/etc/libvirt/qemu/*.xml`.
// If two domains reference the same VF with different types, that VF is marked
// ambiguous (pveTypeAmbiguous) so the libvirt prepare hook handles dynamic switching.
func scanLibvirtVFTypes(host sys.Host) map[devices.BDF]int {
	out := make(map[devices.BDF]int)
	xmlDir := rootRel(host, "/etc/libvirt/qemu")
	entries, err := host.ReadDir(xmlDir)
	if err != nil {
		return out
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".xml") {
			continue
		}
		data, err := host.ReadFile(filepath.Join(xmlDir, de.Name()))
		if err != nil {
			continue
		}
		for vf, vgpuType := range parseLibvirtMetadataVFTypes(string(data)) {
			if existing, exists := out[vf]; !exists {
				out[vf] = vgpuType
			} else if existing != vgpuType {
				out[vf] = pveTypeAmbiguous
			}
		}
	}
	return out
}

func parseLibvirtMetadataVFTypes(raw string) map[devices.BDF]int {
	dec := xml.NewDecoder(strings.NewReader(raw))
	inMetadata := false
	metaDepth := 0
	found := make(map[devices.BDF]int)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if !inMetadata {
				if t.Name.Local == "metadata" {
					inMetadata = true
					metaDepth = 1
				}
				continue
			}
			metaDepth++
			if t.Name.Local == "vgpu" && (t.Name.Space == libvirtMetadataURI || t.Name.Space == "") {
				var vfStr, typeStr string
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "vf":
						vfStr = strings.TrimSpace(a.Value)
					case "type":
						typeStr = strings.TrimSpace(a.Value)
					}
				}
				if vfStr != "" && typeStr != "" {
					if bdf, err := devices.ParseBDF(vfStr); err == nil {
						if tid, err := strconv.Atoi(typeStr); err == nil && tid > 0 {
							found[bdf] = tid
						}
					}
				}
			}
		case xml.EndElement:
			if inMetadata {
				metaDepth--
				if metaDepth <= 0 {
					inMetadata = false
				}
			}
		}
	}
	return found
}
