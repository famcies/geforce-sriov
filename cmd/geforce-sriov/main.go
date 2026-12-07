// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/elfpatch"
	"github.com/noon-at-cgn/geforce-sriov/internal/setup"
	"github.com/noon-at-cgn/geforce-sriov/internal/status"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// version is overridden at link time via -ldflags "-X main.version=$(VERSION)".
var version = devices.Version

func main() {
	ctx := context.Background()
	sysfsRoot, rootDir, rest := extractHostRootFlags(os.Args[1:])
	h := sys.NewRealHost(sysfsRoot, rootDir)
	patcher := newELFPatcher()
	os.Exit(run(ctx, h, patcher, rest, os.Stdin, os.Stdout, os.Stderr))
}

func extractHostRootFlags(args []string) (sysfsRoot, rootDir string, rest []string) {
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--sysfs-root" && i+1 < len(args) {
			sysfsRoot = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--sysfs-root=") {
			sysfsRoot = strings.TrimPrefix(a, "--sysfs-root=")
			continue
		}
		if a == "--root-dir" && i+1 < len(args) {
			rootDir = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--root-dir=") {
			rootDir = strings.TrimPrefix(a, "--root-dir=")
			continue
		}
		rest = append(rest, a)
	}
	return sysfsRoot, rootDir, rest
}

func run(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printMainUsage(stdout, false)
		return status.ExitOK
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "version", "--version", "-V":
		fmt.Fprintf(stdout, "geforce-sriov %s\n", version)
		return status.ExitOK

	case "help", "--help", "-h":
		if len(rest) > 0 {
			return printCommandHelp(rest[0], stdout, stderr)
		}
		printMainUsage(stdout, false)
		return status.ExitOK

	case "--help-all":
		printMainUsage(stdout, true)
		return status.ExitOK

	case "setup":
		if wantsHelp(rest) {
			return printCommandHelp("setup", stdout, stderr)
		}
		return setup.Run(ctx, h, patcher, rest, stdin, stdout, stderr)

	case "activate":
		if wantsHelp(rest) {
			return printCommandHelp("activate", stdout, stderr)
		}
		return runActivate(ctx, h, patcher, rest, stdout, stderr)

	case "livepatch":
		if wantsHelp(rest) {
			return printCommandHelp("livepatch", stdout, stderr)
		}
		return runLivepatch(ctx, h, patcher, rest, stdout, stderr)

	case "retype", "capkeeper":
		if wantsHelp(rest) {
			return printCommandHelp("retype", stdout, stderr)
		}
		return runRetype(ctx, h, rest, stdout, stderr)

	case "rebuild":
		if wantsHelp(rest) {
			return printCommandHelp("rebuild", stdout, stderr)
		}
		return runRebuild(ctx, h, patcher, rest, stdout, stderr)

	case "status":
		if wantsHelp(rest) {
			return printCommandHelp("status", stdout, stderr)
		}
		return status.RunStatusArgs(ctx, h, version, rest, stdout, stderr)

	case "check":
		if wantsHelp(rest) {
			return printCommandHelp("check", stdout, stderr)
		}
		return status.RunCheckArgs(ctx, h, rest, stdout, stderr)

	case "report":
		if wantsHelp(rest) {
			return printCommandHelp("report", stdout, stderr)
		}
		return status.RunReportArgsWithStdin(ctx, h, version, rest, stdin, stdout, stderr)

	case "vm":
		cfg, _ := loadConfigOptional(h, "")
		return vm.RunCommandWithStdin(ctx, h, cfg, rest, stdin, stdout, stderr)

	case "patch":
		return elfpatch.RunCLI(rest, stdout, stderr)

	case "devices":
		if wantsHelp(rest) {
			return printCommandHelp("devices", stdout, stderr)
		}
		return runDevices(h, rest, stdout, stderr)

	case "uninstall":
		if wantsHelp(rest) {
			return printCommandHelp("uninstall", stdout, stderr)
		}
		return status.RunUninstallArgs(ctx, h, rest, stdout, stderr)

	default:
		fmt.Fprintf(stderr, "geforce-sriov: unknown command %q\n\n", cmd)
		printMainUsage(stderr, false)
		return status.ExitUsage
	}
}

func wantsHelp(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

func printMainUsage(w io.Writer, all bool) {
	fmt.Fprintf(w, `geforce-sriov %s - SR-IOV vGPU host setup and lifecycle tool for NVIDIA GPUs

Usage: geforce-sriov <command> [options]

Commands:
  setup       Interactive setup wizard or non-interactive host configuration ('setup --help' for options)
  status      Show concise GPU and driver status (--verbose for full details)
  check       Verify host and VF readiness (exit 0 ready, 1 not ready, 3 config)
  activate    Prepare PCI SR-IOV, load driver, enable VFs, and configure types
  rebuild     Rebuild patched NVIDIA kernel modules for one or all kernels
  vm          Manage vGPU VM attachments, types, and guest-tools ISOs
  report      Generate a sanitized diagnostic report for bug reports
  devices     List installed NVIDIA GPUs (--supported for full 217-GPU catalog)
  uninstall   Restore stock driver/plugin and remove geforce-sriov cleanly
`, version)
	if all {
		fmt.Fprint(w, `
Advanced and internal:
  livepatch   Load the geforce_sriov PCI helper (pci_bus_set_ops, no CONFIG_LIVEPATCH; --load-driver)
  retype      Internal: repair one VF or run the Proxmox FRL/VF-BAR1 capkeeper (alias: capkeeper)
  patch       Standalone ELF binary patcher and module ABI checker
  version     Print the geforce-sriov version
  help        Show help for a command

Global diagnostic flags:
  --sysfs-root PATH   Override /sys root for read-only inspection
  --root-dir PATH     Override / root for read-only inspection
`)
	}
	fmt.Fprintln(w, "\nRun 'geforce-sriov --help-all' for internal and advanced commands (or 'geforce-sriov <command> --help', '--version' / -V).")
}

func printCommandHelp(cmd string, stdout, stderr io.Writer) int {
	switch cmd {
	case "setup":
		setup.PrintHelp(stdout)
	case "status":
		fmt.Fprint(stdout, `Usage: geforce-sriov status [--verbose|-v] [--windows-vm ID|NAME] [--gpu ADDR]

Show host driver, CPU-RM status, GPU table, active warnings, and next command.

Options:
  -v, --verbose            Show build record, patch rows, D194 mechanisms, modprobe, and host checks
  --windows-vm ID|NAME     Query Windows guest HAGS settings via QEMU guest agent (Proxmox VMID or libvirt domain, 15s timeout)
  --gpu ADDR               Show only one GPU PCI address
`)
	case "check":
		fmt.Fprint(stdout, `Usage: geforce-sriov check [--gpu ADDR] [--daemon-ready]

Read-only host and VF readiness check. Exit 0 ready, 1 not ready, 3 config error.

Options:
  --gpu ADDR               Check only one GPU PCI address
  --daemon-ready           Verify pre-daemon VF readiness (used by nvidia-vgpud ExecStartPre)
`)
	case "report":
		fmt.Fprint(stdout, `Usage: geforce-sriov report [--out FILE] [--windows-vm ID|NAME] [--probe-guests | --no-guest-probe]

Generate a sanitized diagnostic report (strips IPs, MACs, UUIDs, host/user names, and license lines).
On an interactive terminal with running vGPU VMs, asks permission before running read-only guest agent probes.

Options:
  --out FILE               Write sanitized report to FILE instead of stdout
  --windows-vm ID|NAME     Include Windows guest HAGS status for Proxmox VMID or libvirt domain
  --probe-guests           Run read-only guest agent diagnostics on running vGPU VMs without prompting
  --no-guest-probe         Skip guest agent diagnostics on running vGPU VMs without prompting
`)
	case "activate":
		fmt.Fprint(stdout, `Usage: sudo geforce-sriov activate [options]

Prepare PCI SR-IOV, load NVIDIA modules, enable VFs, and configure vGPU types.

Options:
  --dry-run                Print planned actions without changing the host
  --force                  Override same-boot prepare-attempt lock
  --clear-lock             Clear prepare-attempt and activating lock files
  --stop-display-manager   Stop display-manager.service while configuring the boot GPU

Advanced:
  --before-daemons         Run boot phase 1 (PCI helper, PCI, driver, VFs, type table)
  --after-daemons          Run boot phase 2 (VF power, types, FRL, scheduler, display)
`)
	case "livepatch":
		fmt.Fprint(stdout, `Usage: sudo geforce-sriov livepatch [--load-driver] [--dry-run]

Load the geforce_sriov PCI helper module (uses pci_bus_set_ops(); no CONFIG_LIVEPATCH
required, cleanly unloadable with modprobe -r when sriov_numvfs=0) with parameters
derived from config. With --load-driver, checks whether nvidia.ko for the running
kernel is missing or changed and rebuilds it before loading nvidia.
`)
	case "retype", "capkeeper":
		fmt.Fprint(stdout, `Usage: sudo geforce-sriov retype [VF_ADDR]
       sudo geforce-sriov capkeeper

With VF_ADDR: reset and restore one idle VF's vGPU type, power/control=on, and vgpu_params.
Without VF_ADDR: restore configured types and vgpu_params on stopped Proxmox/libvirt VFs (capkeeper watch).
`)
	case "rebuild":
		fmt.Fprint(stdout, `Usage: sudo geforce-sriov rebuild [--all | --kernel REL] [--force] [--dry-run]

Rebuild and install patched NVIDIA kernel modules for REL (default: running kernel),
or for every installed kernel with headers when --all is passed.

Options:
  --all                    Rebuild/verify nvidia.ko for every installed kernel with headers
  --kernel REL             Target kernel release (default: uname -r)
  --force                  Force rebuild even when up to date, and allow non-admitted future majors
  --dry-run                Check preconditions without building
`)
	case "uninstall":
		fmt.Fprint(stdout, `Usage: sudo geforce-sriov uninstall [--unload [--stop-display-manager]] [--dry-run]

Restore stock nvidia.ko and libnvidia-vgpu.so, eject guest-tools ISOs, remove
modprobe/systemd/DKMS/hook files, and restore host CUDA/desktop libraries.

Options:
  --unload                 Unload geforce_sriov helpers when zero VFs exist before removing files
  --stop-display-manager   Stop display-manager.service before unloading (requires --unload)
  --dry-run                Show what would be removed without changing the host
`)
	case "devices":
		fmt.Fprint(stdout, `Usage: geforce-sriov devices [--supported]

List installed NVIDIA GPUs on this host (PCI address, model, generation, max VFs,
boot status, driver, and config selection).

Options:
  --supported              Show the full 217-GPU compatibility table and D193 generation ranges
`)
	case "vm":
		fmt.Fprintln(stdout, "Run 'geforce-sriov vm --help' for VM subcommands.")
	case "patch":
		return elfpatch.RunCLI([]string{"--help"}, stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, "Usage: geforce-sriov version (or --version, -V)")
	default:
		fmt.Fprintf(stderr, "geforce-sriov: unknown command %q\n", cmd)
		return status.ExitUsage
	}
	return status.ExitOK
}

// --- Command handlers ---

func runActivate(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("activate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		dryRun        bool
		force         bool
		clearLock     bool
		stopDM        bool
		beforeDaemons bool
		afterDaemons  bool
		cfgPath       string
	)
	fs.BoolVar(&dryRun, "dry-run", false, "print planned actions without mutating")
	fs.BoolVar(&force, "force", false, "override same-boot prepare-attempt lock")
	fs.BoolVar(&clearLock, "clear-lock", false, "clear activation lock files")
	fs.BoolVar(&stopDM, "stop-display-manager", false, "stop display-manager while activating boot GPU")
	fs.BoolVar(&beforeDaemons, "before-daemons", false, "boot phase 1")
	fs.BoolVar(&afterDaemons, "after-daemons", false, "boot phase 2")
	fs.StringVar(&cfgPath, "config", "", "override config path")

	if err := fs.Parse(args); err != nil {
		return status.ExitUsage
	}
	if beforeDaemons && afterDaemons {
		fmt.Fprintln(stderr, "geforce-sriov activate: --before-daemons and --after-daemons are mutually exclusive")
		return status.ExitUsage
	}
	if !dryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov activate: root privileges required (run with sudo)")
		return status.ExitRefused
	}

	cfg, err := loadConfigRequired(h, cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov activate: %v\n", err)
		return status.ExitRefused
	}

	stage := activate.StageFull
	if beforeDaemons {
		stage = activate.StageBeforeDaemons
	} else if afterDaemons {
		stage = activate.StageAfterDaemons
	}

	opts := activate.Options{
		DryRun:    dryRun,
		Force:     force,
		Stage:     stage,
		StopDM:    stopDM,
		ClearLock: clearLock,
		Out:       stdout,
		ErrOut:    stderr,
		GenerateTypeTable: func(cctx context.Context) error {
			return generateTypeTableCallback(cctx, h, cfg)
		},
	}
	if stage == activate.StageBeforeDaemons && !dryRun && !hasCmdlineSkip(h) && patcher != nil {
		opts.BeforeLoadDriver = func(bctx context.Context) {
			_, _ = bootHealIfNeeded(bctx, h, cfg, patcher, stdout, stderr)
		}
	}

	if err := activate.Run(ctx, h, cfg, opts); err != nil {
		return reportActivateErr(err, stderr)
	}
	return status.ExitOK
}

func runLivepatch(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("livepatch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		loadDriver bool
		dryRun     bool
		cfgPath    string
	)
	fs.BoolVar(&loadDriver, "load-driver", false, "also load nvidia kernel modules (with boot auto-rebuild guard)")
	fs.BoolVar(&dryRun, "dry-run", false, "print planned actions without mutating")
	fs.StringVar(&cfgPath, "config", "", "override config path")

	if err := fs.Parse(args); err != nil {
		return status.ExitUsage
	}
	if !dryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov livepatch: root privileges required (run with sudo)")
		return status.ExitRefused
	}

	cfg, err := loadConfigRequired(h, cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov livepatch: %v\n", err)
		return status.ExitRefused
	}

	// Self-healing host update guard: right BEFORE `modprobe nvidia` on --load-driver.
	if loadDriver && !dryRun && !hasCmdlineSkip(h) {
		_, _ = bootHealIfNeeded(ctx, h, cfg, patcher, stdout, stderr)
	}

	err = activate.RunLivepatch(ctx, h, cfg, activate.Options{
		DryRun:     dryRun,
		LoadDriver: loadDriver,
		Out:        stdout,
		ErrOut:     stderr,
	})
	if err != nil {
		return reportActivateErr(err, stderr)
	}
	return status.ExitOK
}

func runRetype(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	if h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov retype: root privileges required (run with sudo)")
		return status.ExitRefused
	}
	if len(args) > 1 {
		fmt.Fprintln(stderr, "Usage: sudo geforce-sriov retype [VF_ADDR]")
		return status.ExitUsage
	}
	cfg, err := loadConfigRequired(h, "")
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov retype: %v\n", err)
		return status.ExitRefused
	}
	vfFilter := ""
	if len(args) == 1 {
		vfFilter = args[0]
	}
	if err := activate.RunRetype(ctx, h, cfg, vfFilter, stdout); err != nil {
		return reportActivateErr(err, stderr)
	}
	return status.ExitOK
}

func runRebuild(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rebuild", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		all     bool
		kernel  string
		force   bool
		dryRun  bool
		cfgPath string
	)
	fs.BoolVar(&all, "all", false, "rebuild/verify nvidia.ko for every installed kernel with headers")
	fs.StringVar(&kernel, "kernel", "", "target kernel release (default: running kernel)")
	fs.BoolVar(&force, "force", false, "force rebuild even when up to date, and allow non-admitted future majors")
	fs.BoolVar(&dryRun, "dry-run", false, "check preconditions without building")
	fs.StringVar(&cfgPath, "config", "", "override config path")

	if err := fs.Parse(args); err != nil {
		return status.ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "geforce-sriov rebuild: unexpected argument %q\n", fs.Arg(0))
		return status.ExitUsage
	}
	if all && kernel != "" {
		fmt.Fprintln(stderr, "geforce-sriov rebuild: --all and --kernel cannot be used together")
		return status.ExitUsage
	}
	if !dryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov rebuild: root privileges required (run with sudo)")
		return status.ExitRefused
	}

	if !dryRun {
		release, err := sys.RunLock(h)
		if err != nil {
			if errors.Is(err, sys.ErrBusy) {
				fmt.Fprintln(stderr, "geforce-sriov rebuild: another geforce-sriov process is running")
				return status.ExitBusy
			}
			fmt.Fprintf(stderr, "geforce-sriov rebuild: failed to acquire lock: %v\n", err)
			return status.ExitFail
		}
		defer release()
	}

	cfg, _ := loadConfigOptional(h, cfgPath)
	rec, _ := readBuildRecord(h, config.DriverBuildPath)
	cards := toDriverCards(h, activate.ScanNVIDIAGPUs(h))

	if all {
		return runRebuildAll(ctx, h, patcher, cfg, rec, cards, force, dryRun, stdout, stderr)
	}

	res, err := driver.Prepare(ctx, h, driver.PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		Kernel:            kernel,
		DriverVersion:     rec.DriverVersion,
		LinuxGuestRunPath: rec.LinuxPkgPath,
		LinuxGuestVersion: rec.LinuxPkgVersion,
		NVKMSSourcePath:   rec.NVKMSPath,
		NVKMSVersion:      rec.NVKMSVersion,
		Patcher:           patcher,
		Force:             force,
		Rebuild:           true,
		DryRun:            dryRun,
	})
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov rebuild: %v\n", err)
		return status.ExitFail
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "geforce-sriov rebuild: warning: %s\n", w)
	}
	if dryRun {
		fmt.Fprintf(stdout, "[dry-run] would rebuild NVIDIA %s for kernel %s\n", res.DriverVersion, res.Kernel)
		return status.ExitOK
	}
	fmt.Fprintf(stdout, "Rebuilt NVIDIA %s for kernel %s (%s).\n", res.DriverVersion, res.Kernel, res.InstalledPath)
	return status.ExitOK
}

func runRebuildAll(
	ctx context.Context,
	h sys.Host,
	patcher driver.Patcher,
	cfg config.Config,
	rec config.BuildRecord,
	cards []driver.CardInfo,
	force, dryRun bool,
	stdout, stderr io.Writer,
) int {
	installed := driver.ListInstalledKernels(h)
	if len(installed) == 0 {
		fmt.Fprintln(stderr, "geforce-sriov rebuild --all: no installed kernels found under /lib/modules")
		return status.ExitFail
	}

	var withHeaders []driver.InstalledKernel
	for _, k := range installed {
		if k.HasHeaders {
			withHeaders = append(withHeaders, k)
		} else {
			fmt.Fprintf(stdout, "[skip]   %s (no headers)\n", k.Release)
		}
	}
	if len(withHeaders) == 0 {
		fmt.Fprintf(stderr, "geforce-sriov rebuild --all: none of the installed kernels have headers (%s)\n",
			driver.FormatInstalledKernels(installed))
		return status.ExitRefused
	}

	runningKernel, _ := h.KernelRelease()
	built, skipped, failed := 0, 0, 0

	for _, k := range withHeaders {
		res, err := driver.Prepare(ctx, h, driver.PrepareOptions{
			Config:            cfg,
			Cards:             cards,
			Kernel:            k.Release,
			DriverVersion:     rec.DriverVersion,
			LinuxGuestRunPath: rec.LinuxPkgPath,
			LinuxGuestVersion: rec.LinuxPkgVersion,
			NVKMSSourcePath:   rec.NVKMSPath,
			NVKMSVersion:      rec.NVKMSVersion,
			Patcher:           patcher,
			Force:             force,
			Rebuild:           force,
			DryRun:            dryRun,
			SkipActiveVFCheck: k.Release != runningKernel,
		})
		if err != nil {
			failed++
			fmt.Fprintf(stderr, "[fail]   %s: %v\n", k.Release, err)
			continue
		}
		for _, w := range res.Warnings {
			fmt.Fprintf(stderr, "geforce-sriov rebuild (%s): warning: %s\n", k.Release, w)
		}
		switch {
		case res.AlreadyPrepared:
			skipped++
			fmt.Fprintf(stdout, "[ok]     %s (NVIDIA %s already up to date)\n", k.Release, res.DriverVersion)
		case dryRun:
			built++
			fmt.Fprintf(stdout, "[dry-run] %s (would rebuild NVIDIA %s)\n", k.Release, res.DriverVersion)
		default:
			built++
			fmt.Fprintf(stdout, "[rebuilt] %s (NVIDIA %s -> %s)\n", k.Release, res.DriverVersion, res.InstalledPath)
		}
	}

	fmt.Fprintf(stdout, "\nSummary: %d rebuilt, %d up to date, %d failed (of %d kernel(s) with headers).\n",
		built, skipped, failed, len(withHeaders))
	if failed > 0 {
		return status.ExitFail
	}
	return status.ExitOK
}

func runDevices(h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("devices", flag.ContinueOnError)
	fs.SetOutput(stderr)
	supported := fs.Bool("supported", false, "show full 217-GPU compatibility table and generation PCI ID ranges")
	if err := fs.Parse(args); err != nil {
		return status.ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "geforce-sriov devices: unexpected argument %q\n", fs.Arg(0))
		return status.ExitUsage
	}
	if *supported {
		return printSupportedDevices(stdout)
	}
	return printInstalledDevices(h, stdout)
}

func printInstalledDevices(h sys.Host, stdout io.Writer) int {
	cards := activate.ScanNVIDIAGPUs(h)
	if len(cards) == 0 {
		fmt.Fprintln(stdout, "No NVIDIA GPUs detected in sysfs.")
		fmt.Fprintln(stdout, "Run 'geforce-sriov devices --supported' for the full 217-GPU compatibility table.")
		return status.ExitOK
	}

	cfg, hasCfg := loadConfigOptional(h, "")
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ADDRESS\tPCI ID\tMODEL\tGEN\tMAX VFS\tBOOT\tDRIVER\tSTATUS")
	for _, c := range cards {
		_, listed := devices.Lookup(c.DeviceID)
		supported := listed || devices.InRange(c.DeviceID)

		model := c.Device.Name
		if model == "" {
			if supported {
				model = fmt.Sprintf("NVIDIA 0x%04x (unlisted)", c.DeviceID)
			} else {
				model = fmt.Sprintf("NVIDIA 0x%04x", c.DeviceID)
			}
		}

		gen := "unsupported"
		maxVFs := "-"
		if supported {
			gen = c.Device.Generation.String()
			mp := devices.PlanMechs(c.CardCaps(), devices.DefaultVFs, cfg.ForceFor(c.BDF))
			if mp.MaxVFs > 0 {
				maxVFs = fmt.Sprintf("%d", mp.MaxVFs)
			} else if ceil := c.Device.Generation.VFCeiling(); ceil > 0 {
				maxVFs = fmt.Sprintf("%d", ceil)
			}
		}

		boot := "no"
		if c.BootVGA {
			boot = "yes"
		}

		drv := c.Driver
		if drv == "" {
			drv = "-"
		}

		st := "unsupported"
		if supported {
			if hasCfg && cfg.HasCard(c.BDF) {
				if listed {
					st = "selected"
				} else {
					st = "selected (unlisted)"
				}
			} else {
				if listed {
					st = "supported"
				} else {
					st = "supported (unlisted)"
				}
			}
		}

		fmt.Fprintf(tw, "%s\t10de:%04x\t%s\t%s\t%s\t%s\t%s\t%s\n",
			c.BDF.String(), c.DeviceID, model, gen, maxVFs, boot, drv, st)
	}
	_ = tw.Flush()
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Use --gpu <ADDRESS> (or short form like 01:00.0) with setup, check, or vm commands.")
	fmt.Fprintln(stdout, "Run 'geforce-sriov devices --supported' for the full 217-GPU compatibility table.")
	return status.ExitOK
}

func printSupportedDevices(stdout io.Writer) int {
	all := devices.All()
	fmt.Fprintf(stdout, "Supported NVIDIA GPUs (%d listed devices):\n\n", len(all))
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PCI ID\tGENERATION\tDIE\tFORM\tMODEL")
	for _, d := range all {
		form := "desktop"
		if d.Laptop {
			form = "laptop"
		}
		fmt.Fprintf(tw, "10de:%04x\t%s\t%s\t%s\t%s\n", d.ID, d.Generation, d.Die, form, d.Name)
	}
	_ = tw.Flush()

	fmt.Fprintln(stdout, "\nGeneration PCI ID ranges (D193 inference for unlisted GPUs):")
	tw = tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "RANGE\tGENERATION\tMAX VFS\tVGPU TARGET")
	for _, r := range devices.IDRanges {
		t := r.Generation.Target()
		fmt.Fprintf(tw, "10de:%04x..10de:%04x\t%s\t%d\t%s (10de:%04x)\n",
			r.First, r.Last, r.Generation, r.Generation.VFCeiling(), t.Name, t.Device)
	}
	_ = tw.Flush()
	return status.ExitOK
}

// --- Helpers ---

func loadConfigOptional(h sys.Host, override string) (config.Config, bool) {
	p := configPath(h, override)
	data, err := h.ReadFile(p)
	if err != nil {
		return config.Default(), false
	}
	res, err := config.Parse(data)
	if err != nil {
		return config.Default(), false
	}
	return res.Config, true
}

func loadConfigRequired(h sys.Host, override string) (config.Config, error) {
	p := configPath(h, override)
	data, err := h.ReadFile(p)
	if err != nil {
		return config.Default(), fmt.Errorf("cannot read %s (%v); run 'sudo geforce-sriov setup'", p, err)
	}
	res, err := config.Parse(data)
	if err != nil {
		return config.Default(), fmt.Errorf("%s: %w", p, err)
	}
	bootBDFs := make(map[devices.BDF]bool)
	for _, pf := range res.Config.BDFs {
		if card := activate.InspectCard(h, pf); card.Present && card.BootVGA {
			bootBDFs[pf] = true
		}
	}
	if err := res.Config.ValidateForHost(bootBDFs); err != nil {
		return config.Default(), fmt.Errorf("%s: %w", p, err)
	}
	return res.Config, nil
}

func configPath(h sys.Host, override string) string {
	if override != "" {
		return override
	}
	if env := h.Getenv(config.EnvConfigPath); env != "" {
		return env
	}
	return h.RootPath(strings.TrimPrefix(config.DefaultConfigPath, "/"))
}

func generateTypeTableCallback(ctx context.Context, h sys.Host, cfg config.Config) error {
	actCards := activate.ScanNVIDIAGPUs(h)
	drvCards := toDriverCards(h, actCards)

	if res, err := h.Run(ctx, "nvidia-smi", "--query-gpu=pci.bus_id,memory.total", "--format=csv,noheader,nounits"); err == nil && res.ExitCode == 0 {
		memByBDF := driver.ParseNvidiaSMIMemory(res.Stdout)
		for i := range drvCards {
			if mib, ok := memByBDF[drvCards[i].BDF]; ok {
				drvCards[i].FBTotalMiB = mib
			}
		}
	}

	driverVer := ""
	if v, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia", "version")); err == nil && v != "" {
		driverVer = v
	} else if rec, ok := readBuildRecord(h, config.DriverBuildPath); ok {
		driverVer = rec.DriverVersion
	}

	_, err := driver.GenerateTypeTable(ctx, h, cfg, drvCards, driverVer)
	return err
}

func hasCmdlineSkip(h sys.Host) bool {
	cmdline, err := h.Cmdline()
	if err != nil {
		return false
	}
	for _, tok := range strings.Fields(cmdline) {
		if tok == "geforce_sriov.skip" || strings.HasPrefix(tok, "geforce_sriov.skip=") {
			return true
		}
	}
	return false
}

func reportActivateErr(err error, stderr io.Writer) int {
	var ee *activate.ExitError
	if errors.As(err, &ee) {
		fmt.Fprintf(stderr, "geforce-sriov: %s\n", ee.Error())
		return ee.Code
	}
	fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
	return status.ExitFail
}
