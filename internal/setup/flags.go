package setup

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// CLI exit codes matching cmd/geforce-sriov contract.
const (
	ExitOK        = 0
	ExitFail      = 1
	ExitUsage     = 2
	ExitRefused   = 3
	ExitBusy      = 4
	ExitColdCycle = 5
)

// Flags holds all parsed options for `geforce-sriov setup`.
type Flags struct {
	VGPUBundle  string
	NVKMSSource string

	Devices     []devices.BDF
	DevicesSet  bool
	VFsGlobal   int
	VFsPerCard  map[devices.BDF]int
	TypeGlobal  int
	TypeClear   bool
	TypePerCard map[devices.BDF]int // 0 value in map means clear per-card override ("default")

	VFTypesPerCard map[devices.BDF][]int // nil slice in map means clear per-card override ("default")

	SchedGlobal  config.SchedulerPolicy
	SchedPerCard map[devices.BDF]config.SchedulerPolicy // "" value in map means clear ("default")

	FRLGlobal  config.FRLMode // UX-D3: bare default|off applies to all selected GPUs
	FRLPerCard map[devices.BDF]config.FRLMode

	ForceMechPerCard map[devices.BDF]devices.MechMask // 0 value in map means clear ("none"/"default")

	ARI               bool
	ARISet            bool
	VFBAR1            string // global override ("auto", "off", or canonical power-of-two size)
	VFBAR1Set         bool
	VFBAR1PerCard     map[devices.BDF]string // "" value in map means clear per-card override ("default")
	LiveMigration     bool
	LiveMigrationSet  bool
	DCUnlocks         bool
	DCUnlocksSet      bool
	TensorFP32        bool
	TensorFP32Set     bool
	MIG               bool
	MIGSet            bool
	OpenCScheduler    bool
	OpenCSchedulerSet bool

	HostDisplay   *config.HostDisplayMode
	HostCUDA      *bool
	P2P           *string
	P2PSet        bool
	GuestTools    *bool
	Storage       string
	Download      *bool
	Yes           bool
	DryRun        bool
	Force         bool
	AcceptLicense bool
	SkipDriver    bool
	StopDM        bool
	Help          bool
}

func newFlags() Flags {
	return Flags{
		VFsPerCard:       make(map[devices.BDF]int),
		TypePerCard:      make(map[devices.BDF]int),
		VFTypesPerCard:   make(map[devices.BDF][]int),
		SchedPerCard:     make(map[devices.BDF]config.SchedulerPolicy),
		FRLPerCard:       make(map[devices.BDF]config.FRLMode),
		VFBAR1PerCard:    make(map[devices.BDF]string),
		ForceMechPerCard: make(map[devices.BDF]devices.MechMask),
		ARI:              true,
		LiveMigration:    true,
		DCUnlocks:        true,
		TensorFP32:       true,
		MIG:              true,
	}
}

// ParseFlags parses setup CLI arguments in any order.
// Relative paths for --bundle and --nvkms-source are resolved through h (UX10).
func ParseFlags(h sys.Host, args []string) (Flags, error) {
	f := newFlags()
	seenDev := make(map[devices.BDF]bool)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return f, fmt.Errorf("unexpected positional argument %q", args[i+1])
			}
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return f, fmt.Errorf("unexpected positional argument %q (use --help for options)", arg)
		}

		name, val, hasEq := strings.Cut(arg, "=")
		nextVal := func(optName string) (string, error) {
			if hasEq {
				if val == "" {
					return "", fmt.Errorf("%s requires a value", optName)
				}
				return val, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s requires a value", optName)
			}
			i++
			if args[i] == "" {
				return "", fmt.Errorf("%s requires a value", optName)
			}
			return args[i], nil
		}
		noVal := func(optName string) error {
			if hasEq {
				return fmt.Errorf("%s does not take a value", optName)
			}
			return nil
		}

		switch name {
		case "-h", "--help":
			if err := noVal(name); err != nil {
				return f, err
			}
			f.Help = true
			return f, nil

		case "--bundle":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			resolved, err := bundle.ResolvePath(h, v)
			if err != nil {
				return f, fmt.Errorf("--bundle: %w", err)
			}
			f.VGPUBundle = resolved

		case "--nvkms-source":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			resolved, err := bundle.ResolvePath(h, v)
			if err != nil {
				return f, fmt.Errorf("--nvkms-source: %w", err)
			}
			f.NVKMSSource = resolved

		case "--gpu":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			f.DevicesSet = true
			for _, part := range strings.Split(v, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					return f, fmt.Errorf("--gpu: empty PCI address in %q", v)
				}
				bdf, err := devices.ParsePF(part)
				if err != nil {
					return f, fmt.Errorf("--gpu %q: %w", part, err)
				}
				if !seenDev[bdf] {
					seenDev[bdf] = true
					f.Devices = append(f.Devices, bdf)
				}
			}

		case "--vfs":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			if lhs, rhs, ok := strings.Cut(v, "="); ok {
				bdf, err := devices.ParsePF(lhs)
				if err != nil {
					return f, fmt.Errorf("--vfs %q: %w", v, err)
				}
				n, err := parseVFCount(rhs)
				if err != nil {
					return f, fmt.Errorf("--vfs %q: %w", v, err)
				}
				f.VFsPerCard[bdf] = n
			} else {
				n, err := parseVFCount(v)
				if err != nil {
					return f, fmt.Errorf("--vfs %q: %w", v, err)
				}
				f.VFsGlobal = n
			}

		case "--type":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			if lhs, rhs, ok := strings.Cut(v, "="); ok {
				bdf, err := devices.ParsePF(lhs)
				if err != nil {
					return f, fmt.Errorf("--type %q: %w", v, err)
				}
				if strings.EqualFold(rhs, "default") {
					f.TypePerCard[bdf] = 0
				} else {
					id, err := parseTypeID(rhs)
					if err != nil {
						return f, fmt.Errorf("--type %q: %w", v, err)
					}
					f.TypePerCard[bdf] = id
				}
			} else if strings.EqualFold(v, "default") {
				f.TypeGlobal = 0
				f.TypeClear = true
			} else {
				id, err := parseTypeID(v)
				if err != nil {
					return f, fmt.Errorf("--type %q: %w", v, err)
				}
				f.TypeGlobal = id
				f.TypeClear = false
			}

		case "--vf-types":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			lhs, rhs, ok := strings.Cut(v, "=")
			if !ok {
				return f, fmt.Errorf("--vf-types expects ADDR=ID,ID,... or ADDR=default (got %q)", v)
			}
			bdf, err := devices.ParsePF(lhs)
			if err != nil {
				return f, fmt.Errorf("--vf-types %q: %w", v, err)
			}
			if strings.EqualFold(rhs, "default") {
				f.VFTypesPerCard[bdf] = nil
				continue
			}
			parts := strings.Split(rhs, ",")
			if len(parts) == 0 || len(parts) > devices.VFsMax {
				return f, fmt.Errorf("--vf-types %q: must list 1..%d type IDs", v, devices.VFsMax)
			}
			ids := make([]int, 0, len(parts))
			for _, p := range parts {
				id, err := parseTypeID(strings.TrimSpace(p))
				if err != nil {
					return f, fmt.Errorf("--vf-types %q: %w", v, err)
				}
				ids = append(ids, id)
			}
			f.VFTypesPerCard[bdf] = ids

		case "--scheduler":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			if lhs, rhs, ok := strings.Cut(v, "="); ok {
				bdf, err := devices.ParsePF(lhs)
				if err != nil {
					return f, fmt.Errorf("--scheduler %q: %w", v, err)
				}
				if strings.EqualFold(rhs, "default") {
					f.SchedPerCard[bdf] = ""
				} else {
					pol, err := parseSchedulerFlag(rhs)
					if err != nil {
						return f, fmt.Errorf("--scheduler %q: %w", v, err)
					}
					f.SchedPerCard[bdf] = pol
				}
			} else {
				pol, err := parseSchedulerFlag(v)
				if err != nil {
					return f, fmt.Errorf("--scheduler %q: %w", v, err)
				}
				f.SchedGlobal = pol
			}

		case "--fps-cap":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			if lhs, rhs, ok := strings.Cut(v, "="); ok {
				bdf, err := devices.ParsePF(lhs)
				if err != nil {
					return f, fmt.Errorf("--fps-cap %q: %w", v, err)
				}
				mode, err := parseFRLFlag(rhs)
				if err != nil {
					return f, fmt.Errorf("--fps-cap %q: %w", v, err)
				}
				f.FRLPerCard[bdf] = mode
			} else {
				// UX-D3: bare default|off applies to all selected GPUs.
				mode, err := parseFRLFlag(v)
				if err != nil {
					return f, fmt.Errorf("--fps-cap %q: %w", v, err)
				}
				f.FRLGlobal = mode
			}

		case "--mechanisms":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			lhs, rhs, ok := strings.Cut(v, "=")
			if !ok {
				return f, fmt.Errorf("--mechanisms expects ADDR=livepatch,identity,vfcount (got %q)", v)
			}
			bdf, err := devices.ParsePF(lhs)
			if err != nil {
				return f, fmt.Errorf("--mechanisms %q: %w", v, err)
			}
			if strings.EqualFold(rhs, "none") || strings.EqualFold(rhs, "default") {
				f.ForceMechPerCard[bdf] = 0
				continue
			}
			mask, err := devices.ParseMechs(strings.ToLower(rhs))
			if err != nil {
				return f, fmt.Errorf("--mechanisms %q: %w", v, err)
			}
			f.ForceMechPerCard[bdf] = mask

		case "--host-display":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			var mode config.HostDisplayMode
			switch strings.ToLower(v) {
			case "off":
				mode = config.HostDisplayOff
			case "console":
				mode = config.HostDisplayConsole
			case "desktop":
				mode = config.HostDisplayDesktop
			default:
				return f, fmt.Errorf("--host-display must be off, console, or desktop (got %q)", v)
			}
			f.HostDisplay = &mode

		case "--host-cuda":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.HostCUDA = &b

		case "--p2p":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			mode, err := config.NormalizeP2P(v)
			if err != nil {
				return f, fmt.Errorf("--p2p must be off, on, or cross (got %q)", v)
			}
			f.P2P = &mode
			f.P2PSet = true

		case "--ari":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.ARI = b
			f.ARISet = true

		case "--vf-bar1":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			f.VFBAR1Set = true
			if lhs, rhs, ok := strings.Cut(v, "="); ok {
				bdf, err := devices.ParsePF(lhs)
				if err != nil {
					return f, fmt.Errorf("--vf-bar1 %q: %w", v, err)
				}
				if strings.EqualFold(rhs, "default") {
					f.VFBAR1PerCard[bdf] = ""
				} else {
					norm, _, err := config.NormalizeVFBAR1(rhs)
					if err != nil {
						return f, fmt.Errorf("--vf-bar1 %q: %w", v, err)
					}
					f.VFBAR1PerCard[bdf] = norm
				}
			} else {
				norm, _, err := config.NormalizeVFBAR1(v)
				if err != nil {
					return f, fmt.Errorf("--vf-bar1 %q: %w", v, err)
				}
				f.VFBAR1 = norm
			}

		case "--live-migration":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.LiveMigration = b
			f.LiveMigrationSet = true

		case "--dc-unlocks":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.DCUnlocks = b
			f.DCUnlocksSet = true

		case "--tensor-fp32":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.TensorFP32 = b
			f.TensorFP32Set = true

		case "--mig":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.MIG = b
			f.MIGSet = true

		case "--openc-scheduler":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.OpenCScheduler = b
			f.OpenCSchedulerSet = true

		case "--guest-tools":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.GuestTools = &b

		case "--storage":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			if strings.ContainsAny(v, " \t/") {
				return f, fmt.Errorf("--storage: invalid Proxmox storage name %q", v)
			}
			f.Storage = v

		case "--download":
			v, err := nextVal(name)
			if err != nil {
				return f, err
			}
			b, err := parseOnOffFlag(name, v)
			if err != nil {
				return f, err
			}
			f.Download = &b

		case "-y", "--yes":
			if err := noVal(name); err != nil {
				return f, err
			}
			f.Yes = true

		case "--dry-run":
			if err := noVal(name); err != nil {
				return f, err
			}
			f.DryRun = true

		case "--force":
			if err := noVal(name); err != nil {
				return f, err
			}
			f.Force = true

		case "--accept-nvidia-license":
			if err := noVal(name); err != nil {
				return f, err
			}
			f.AcceptLicense = true

		case "--skip-driver":
			if err := noVal(name); err != nil {
				return f, err
			}
			f.SkipDriver = true

		case "--stop-display-manager":
			if err := noVal(name); err != nil {
				return f, err
			}
			f.StopDM = true

		default:
			return f, fmt.Errorf("unknown option %q (use --help for options)", name)
		}
	}

	return f, nil
}

func parseVFCount(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > devices.VFsMax {
		return 0, fmt.Errorf("VF count must be 1..%d (got %q)", devices.VFsMax, s)
	}
	return n, nil
}

func parseTypeID(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 999999 {
		return 0, fmt.Errorf("vGPU type ID must be 1..999999 (got %q)", s)
	}
	return n, nil
}

func parseSchedulerFlag(s string) (config.SchedulerPolicy, error) {
	switch config.SchedulerPolicy(strings.ToLower(s)) {
	case config.SchedBestEffort, config.SchedEqualShare, config.SchedFixedShare:
		return config.SchedulerPolicy(strings.ToLower(s)), nil
	default:
		return "", fmt.Errorf("scheduler must be best-effort, equal-share, or fixed-share (got %q)", s)
	}
}

func parseFRLFlag(s string) (config.FRLMode, error) {
	switch config.FRLMode(strings.ToLower(s)) {
	case config.FRLDefault, config.FRLOff:
		return config.FRLMode(strings.ToLower(s)), nil
	default:
		return "", fmt.Errorf("frame-rate cap must be default or off (got %q)", s)
	}
}

func parseOnOffFlag(flagName, s string) (bool, error) {
	switch strings.ToLower(s) {
	case "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be on or off (got %q)", flagName, s)
	}
}

// PrintHelp writes the usage page for `geforce-sriov setup --help`.
func PrintHelp(w io.Writer) {
	fmt.Fprint(w, `Usage: sudo geforce-sriov setup [OPTIONS]

Configure NVIDIA GPUs for SR-IOV vGPU, prepare the host driver, install systemd
units, build the guest-tools ISO, and activate VFs.

Options:
  --bundle PATH               Path to NVIDIA vGPU zip or extracted folder (relative paths allowed)
  --gpu ADDR[,ADDR...]        Select GPU PCI address (repeatable, e.g. 0000:01:00.0 or 01:00.0)
  --vfs N|ADDR=N              VF count (1..32), globally or per GPU
  --type ID|ADDR=ID|default   vGPU type ID, globally or per GPU (default or ADDR=default restores automatic choice)
  --vf-types ADDR=ID,ID,...   Mixed vGPU type IDs per VF on ADDR (ADDR=default clears mixed sizes)
  --scheduler POLICY|ADDRESS=POLICY|default
                              best-effort, equal-share, or fixed-share
                              (ADDRESS=default follows the host scheduler again)
  --fps-cap default|off|ADDR=default|off
                              Frame-rate cap for best-effort GPUs (bare value applies to all selected GPUs)
  --host-display MODE         off (default), console (TTY/KMS on boot GPU), or desktop (console + X11/Wayland/Vulkan libs)
  --host-cuda on|off          Install host CUDA/NVENC/NVDEC libraries and nvidia-uvm (default: off; orthogonal to --host-display)
  --ari on|off                PCIe ARI 8-bit function routing for >4 VFs (default: on)
  --vf-bar1 MODE|ADDR=MODE    VF Resizable BAR1 sizing: auto (default), off, or power-of-two 64m..32g (ADDR=default clears)
  --live-migration on|off     vGPU live migration support (default: on)
  --p2p off|on|cross          Host Type 2 BAR1 P2P (on default on R620+; off=stock; cross=cross-gen + libcuda patch)
  --dc-unlocks on|off         Bare-metal datacenter unlocks: NVENC, RDMA, Green Contexts, MPS, Quadro brand (default: on)
  --tensor-fp32 on|off        Unlock 2x FP32-accumulate Tensor Core rate on Ampere/Ada (default: on)
  --mig on|off                Blackwell Universal MIG mode (R620+ Blackwell only; default: on)
  --guest-tools on|off        Build and place the combined guest-tools ISO (default: on)
  --storage NAME              Proxmox ISO storage name for guest-tools ISO (default: local)
  -y, --yes                   Run non-interactively (required when stdin is not a terminal)
  --dry-run                   Show planned actions without modifying the host

Advanced:
  --nvkms-source PATH         Path to NVIDIA open-gpu-kernel-modules tarball or folder
  --download on|off           Allow downloading matching open-gpu-kernel-modules source (default: on)
  --accept-nvidia-license     Accept NVIDIA's driver software license non-interactively
  --skip-driver               Update config, units, and activation without rebuilding the host driver
  --stop-display-manager      Stop the host display manager during driver load/activation
  --mechanisms ADDR=MECHS     Force D194 mechanisms (livepatch,identity,vfcount; ADDR=none clears)
  --openc-scheduler on|off    Use open-C cprm-nostall-nvc.patch instead of default binary scheduler patch (default: off)
  --force                     Allow untested driver majors or override non-fatal checks
  -h, --help                  Show this help
`)
}

// FormatReproducibleCommand builds the exact copy-pasteable non-interactive
// `sudo geforce-sriov setup --yes ...` command reproducing plan.
func FormatReproducibleCommand(plan *SetupPlan) string {
	args := []string{"sudo", "geforce-sriov", "setup", "--yes"}

	for _, bdf := range plan.Config.BDFs {
		args = append(args, "--gpu", bdf.String())
	}

	if plan.Config.VFs > 0 && plan.Config.VFs != devices.DefaultVFs {
		args = append(args, "--vfs", strconv.Itoa(plan.Config.VFs))
	}
	for _, bdf := range sortedBDFKeys(plan.Config.VFsPerCard) {
		v := plan.Config.VFsPerCard[bdf]
		if v > 0 {
			args = append(args, "--vfs", fmt.Sprintf("%s=%d", bdf, v))
		}
	}

	if plan.Config.Type > 0 {
		args = append(args, "--type", strconv.Itoa(plan.Config.Type))
	}
	for _, bdf := range sortedBDFKeys(plan.Config.TypePerCard) {
		if id := plan.Config.TypePerCard[bdf]; id > 0 {
			args = append(args, "--type", fmt.Sprintf("%s=%d", bdf, id))
		}
	}

	for _, bdf := range sortedBDFKeys(plan.Config.VFTypesPerCard) {
		ids := plan.Config.VFTypesPerCard[bdf]
		if len(ids) == 0 {
			continue
		}
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = strconv.Itoa(id)
		}
		args = append(args, "--vf-types", fmt.Sprintf("%s=%s", bdf, strings.Join(parts, ",")))
	}

	if plan.Config.Scheduler != "" && plan.Config.Scheduler != config.SchedBestEffort {
		args = append(args, "--scheduler", string(plan.Config.Scheduler))
	}
	for _, bdf := range sortedBDFKeys(plan.Config.SchedulerPerCard) {
		if s := plan.Config.SchedulerPerCard[bdf]; s != "" {
			args = append(args, "--scheduler", fmt.Sprintf("%s=%s", bdf, s))
		}
	}

	if plan.Config.FRL == config.FRLOff {
		args = append(args, "--fps-cap", "off")
	}
	for _, bdf := range sortedBDFKeys(plan.Config.FRLPerCard) {
		if m := plan.Config.FRLPerCard[bdf]; m != "" {
			args = append(args, "--fps-cap", fmt.Sprintf("%s=%s", bdf, m))
		}
	}

	for _, bdf := range sortedBDFKeys(plan.Config.ForcePerCard) {
		if m := plan.Config.ForcePerCard[bdf]; m != 0 {
			args = append(args, "--mechanisms", fmt.Sprintf("%s=%s", bdf, m.String()))
		}
	}

	if plan.Config.HostDisplay != "" && plan.Config.HostDisplay != config.HostDisplayOff {
		args = append(args, "--host-display", string(plan.Config.HostDisplay))
	}
	if plan.Config.HostCUDA {
		args = append(args, "--host-cuda", "on")
	}
	if !plan.Config.ARI {
		args = append(args, "--ari", "off")
	}
	if vb := strings.TrimSpace(plan.Config.VFBAR1); vb != "" {
		if norm, _, err := config.NormalizeVFBAR1(vb); err == nil {
			vb = norm
		}
		if vb != config.VFBAR1Auto {
			args = append(args, "--vf-bar1", vb)
		}
	}
	for _, bdf := range sortedBDFKeys(plan.Config.VFBAR1PerCard) {
		if vb := strings.TrimSpace(plan.Config.VFBAR1PerCard[bdf]); vb != "" {
			if norm, _, err := config.NormalizeVFBAR1(vb); err == nil {
				vb = norm
			}
			args = append(args, "--vf-bar1", fmt.Sprintf("%s=%s", bdf, vb))
		}
	}
	if !plan.Config.LiveMigration {
		args = append(args, "--live-migration", "off")
	}
	if p2p := plan.Config.P2PMode(); p2p != config.P2POn {
		args = append(args, "--p2p", p2p)
	}
	if !plan.Config.DCUnlocks {
		args = append(args, "--dc-unlocks", "off")
	}
	if !plan.Config.TensorFP32 {
		args = append(args, "--tensor-fp32", "off")
	}
	if !plan.Config.BlackwellMIG {
		args = append(args, "--mig", "off")
	}
	if plan.Config.OpenCScheduler {
		args = append(args, "--openc-scheduler", "on")
	}
	if !plan.Config.GuestTools {
		args = append(args, "--guest-tools", "off")
	}
	if plan.Config.GuestToolsStorage != "" && plan.Config.GuestToolsStorage != config.DefaultStorage {
		args = append(args, "--storage", shellQuote(plan.Config.GuestToolsStorage))
	}

	if plan.SkipDriver {
		args = append(args, "--skip-driver")
	} else if plan.BundlePath != "" {
		args = append(args, "--bundle", shellQuote(plan.BundlePath))
	}
	if plan.NVKMSSource != "" {
		args = append(args, "--nvkms-source", shellQuote(plan.NVKMSSource))
	}
	if !plan.Download {
		args = append(args, "--download", "off")
	}
	if plan.AcceptLicense || (!plan.SkipDriver && plan.NeedsHostInstall) {
		args = append(args, "--accept-nvidia-license")
	}
	if plan.StopDM {
		args = append(args, "--stop-display-manager")
	}
	if plan.Force {
		args = append(args, "--force")
	}

	return strings.Join(args, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '/' || c == '.' || c == '-' || c == '_' || c == ':' || c == '=' || c == ',') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func sortedBDFKeys[V any](m map[devices.BDF]V) []devices.BDF {
	keys := make([]devices.BDF, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Compare(keys[j]) < 0 })
	return keys
}
