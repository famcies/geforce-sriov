package driver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const sample580NVC = `
static NV_STATUS
nvidia_suspend(
    struct device *dev,
    nv_pm_action_t pm_action,
    NvBool is_procfs_suspend
)
{
    NV_STATUS status = NV_OK;
    struct pci_dev *pci_dev = NULL;
    nv_linux_state_t *nvl;
    nv_state_t *nv;

    if (dev_is_pci(dev))
    {
        pci_dev = to_pci_dev(dev);
        nvl = pci_get_drvdata(pci_dev);
    }
    return status;
}

static NV_STATUS
nvidia_resume(
    struct device *dev,
    nv_pm_action_t pm_action
)
{
    NV_STATUS status = NV_OK;
    struct pci_dev *pci_dev;
#if defined(NV_PM_RUNTIME_AVAILABLE)
    struct pci_bus *bus;
#endif
    nv_linux_state_t *nvl;
    return status;
}

int nv_pmops_runtime_suspend(
    struct device *dev
)
{
#if defined(CONFIG_PM_DEVFREQ)
    struct pci_dev *pci_dev = to_pci_dev(dev);
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);
#endif
    int err = 0;

    err = nvidia_transition_dynamic_power(dev, NV_TRUE);
    return err;
}

int nv_pmops_runtime_resume(
    struct device *dev
)
{
#if defined(CONFIG_PM_DEVFREQ)
    struct pci_dev *pci_dev = to_pci_dev(dev);
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);
#endif
    int err;

    err = nvidia_transition_dynamic_power(dev, NV_FALSE);
    return err;
}
`

const sample580NVPciC = `
static void
nv_pci_shutdown(struct pci_dev *pci_dev)
{
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);

    if (nvl != NULL)
    {
        nv_state_t *nv = NV_STATE_PTR(nvl);
        nvidia_modeset_remove(nv->gpu_id);
    }
}
`

const sample620NVC = `
static NV_STATUS
nvidia_suspend(
    struct device *dev,
    nv_pm_action_t pm_action,
    NvBool is_procfs_suspend
)
{
    NV_STATUS status = NV_OK;
    struct pci_dev *pci_dev = NULL;
    nv_linux_state_t *nvl;
    nv_state_t *nv;

    return status;
}

static NV_STATUS
nvidia_resume(
    struct device *dev,
    nv_pm_action_t pm_action
)
{
    NV_STATUS status = NV_OK;
    struct pci_dev *pci_dev;
    nv_linux_state_t *nvl;
    nv_state_t *nv;

    return status;
}

int nv_pmops_runtime_suspend(
    struct device *dev
)
{
    int err = 0;
    struct pci_dev *pci_dev = to_pci_dev(dev);
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);
    nv_state_t *nv = NV_STATE_PTR(nvl);

    err = nvidia_transition_dynamic_power(dev, NV_TRUE);
    return err;
}

int nv_pmops_runtime_resume(
    struct device *dev
)
{
    int err = 0;

    err = nvidia_transition_dynamic_power(dev, NV_FALSE);
    return err;
}
`

const sample620NVPciC = `
static void
nv_pci_shutdown(struct pci_dev *pci_dev)
{
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);

    if (!nvl || (nvl->pci_dev != pci_dev))
    {
        return;
    }

    nv_pci_remove_helper(pci_dev, false);
}
`

const sample620OpenNVC = `
static NV_STATUS
nvidia_suspend(
    struct device *dev,
    nv_pm_action_t pm_action,
    NvBool is_procfs_suspend
)
{
    NV_STATUS status = NV_OK;
    struct pci_dev *pci_dev = NULL;
    nv_linux_state_t *nvl;
    nv_state_t *nv;

    return status;
}

static NV_STATUS
nvidia_resume(
    struct device *dev,
    nv_pm_action_t pm_action
)
{
    NV_STATUS status = NV_OK;
    struct pci_dev *pci_dev;
#if defined(NV_PM_RUNTIME_AVAILABLE) && defined(NV_PM_DOMAIN_AVAILABLE)
    struct pci_bus *bus;
    struct pci_host_bridge *bridge;
    struct device *ctrl;
#endif
    nv_linux_state_t *nvl;
    nv_state_t *nv;

    return status;
}

int nv_pmops_runtime_suspend(
    struct device *dev
)
{
    int err = 0;
    struct pci_dev *pci_dev = to_pci_dev(dev);
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);
    nv_state_t *nv = NV_STATE_PTR(nvl);

    err = nvidia_transition_dynamic_power(dev, NV_TRUE);
    return err;
}

int nv_pmops_runtime_resume(
    struct device *dev
)
{
    int err = 0;
#if defined(CONFIG_PM_DEVFREQ)
    struct pci_dev *pci_dev = to_pci_dev(dev);
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);
    int (*resume_devfreq_cb)(struct device *dev);

    nv_pci_tegra_boost_clocks(dev);
#endif

    err = nvidia_transition_dynamic_power(dev, NV_FALSE);
    return err;
}
`

func TestApplyVirtfnPMShutdownGuard_580And620(t *testing.T) {
	cases := []struct {
		name             string
		nvc              string
		nvpcic           string
		wantRtSuspendCtx string
		wantRtResumeCtx  string
		wantResumeCtx    string
	}{
		{
			name:             "R580",
			nvc:              sample580NVC,
			nvpcic:           sample580NVPciC,
			wantRtSuspendCtx: "    int err = 0;\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return -EBUSY;\n#endif\n",
			wantRtResumeCtx:  "    int err;\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return 0;\n#endif\n",
			wantResumeCtx:    "    nv_linux_state_t *nvl;\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return NV_OK;\n#endif\n",
		},
		{
			name:             "R620",
			nvc:              sample620NVC,
			nvpcic:           sample620NVPciC,
			wantRtSuspendCtx: "    nv_state_t *nv = NV_STATE_PTR(nvl);\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return -EBUSY;\n#endif\n",
			wantRtResumeCtx:  "    int err = 0;\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return 0;\n#endif\n",
			wantResumeCtx:    "    nv_state_t *nv;\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return NV_OK;\n#endif\n",
		},
		{
			name:             "R620-Open-Devfreq",
			nvc:              sample620OpenNVC,
			nvpcic:           sample620NVPciC,
			wantRtSuspendCtx: "    nv_state_t *nv = NV_STATE_PTR(nvl);\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return -EBUSY;\n#endif\n",
			wantRtResumeCtx:  "    nv_pci_tegra_boost_clocks(dev);\n#endif\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return 0;\n#endif\n",
			wantResumeCtx:    "    nv_state_t *nv;\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return NV_OK;\n#endif\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			tree := "/tmp/tree-" + tc.name
			fh.AddFile(tree+"/nvidia/nv.c", tc.nvc)
			fh.AddFile(tree+"/nvidia/nv-pci.c", tc.nvpcic)

			if err := ApplyVirtfnPMShutdownGuard(fh, tree); err != nil {
				t.Fatalf("ApplyVirtfnPMShutdownGuard(%s) failed: %v", tc.name, err)
			}

			gotNVC, err := fh.ReadFile(tree + "/nvidia/nv.c")
			if err != nil {
				t.Fatalf("read patched nv.c: %v", err)
			}
			gotNVPciC, err := fh.ReadFile(tree + "/nvidia/nv-pci.c")
			if err != nil {
				t.Fatalf("read patched nv-pci.c: %v", err)
			}

			nvcStr := string(gotNVC)
			// Verify each guard sits AFTER local variable declarations (C90 -Wdeclaration-after-statement clean).
			if !strings.Contains(nvcStr, tc.wantRtSuspendCtx) {
				t.Fatalf("nv_pmops_runtime_suspend guard missing or misplaced (must follow locals):\n%s", nvcStr)
			}
			if !strings.Contains(nvcStr, tc.wantRtResumeCtx) {
				t.Fatalf("nv_pmops_runtime_resume guard missing or misplaced (must follow locals):\n%s", nvcStr)
			}
			if !strings.Contains(nvcStr, tc.wantResumeCtx) {
				t.Fatalf("nvidia_resume guard missing or misplaced (must follow locals):\n%s", nvcStr)
			}
			if strings.Count(nvcStr, "if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n        return NV_OK;") != 2 {
				t.Fatalf("expected nvidia_suspend and nvidia_resume guards in nv.c:\n%s", nvcStr)
			}
			nvpciStr := string(gotNVPciC)
			if !strings.Contains(nvpciStr, "    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);\n#ifdef NV_PCI_SRIOV_SUPPORT\n    if (pci_dev->is_virtfn)\n        return;\n#endif\n") {
				t.Fatalf("nv_pci_shutdown guard missing or misplaced (must follow local nvl decl):\n%s", nvpciStr)
			}

			// Verify idempotency: second call succeeds with byte-identical output.
			if err := ApplyVirtfnPMShutdownGuard(fh, tree); err != nil {
				t.Fatalf("second ApplyVirtfnPMShutdownGuard(%s) failed: %v", tc.name, err)
			}
			gotNVC2, _ := fh.ReadFile(tree + "/nvidia/nv.c")
			gotNVPciC2, _ := fh.ReadFile(tree + "/nvidia/nv-pci.c")
			if string(gotNVC2) != nvcStr || string(gotNVPciC2) != nvpciStr {
				t.Fatalf("ApplyVirtfnPMShutdownGuard(%s) is not idempotent", tc.name)
			}
		})
	}
}

func TestApplyVirtfnPMShutdownGuard_FailsClosedOnMissingAnchorAndSymlink(t *testing.T) {
	t.Run("missing_nv_pci_shutdown_leaves_nv_c_untouched", func(t *testing.T) {
		fh := sys.NewFakeHost()
		tree := "/tmp/tree-missing"
		fh.AddFile(tree+"/nvidia/nv.c", sample620NVC)
		fh.AddFile(tree+"/nvidia/nv-pci.c", "static void other_fn(void)\n{\n}\n")

		err := ApplyVirtfnPMShutdownGuard(fh, tree)
		if err == nil || !strings.Contains(err.Error(), "nv_pci_shutdown") {
			t.Fatalf("expected error naming nv_pci_shutdown, got %v", err)
		}
		// All-or-nothing: nv.c must not have been modified when nv-pci.c failed validation.
		afterNVC, _ := fh.ReadFile(tree + "/nvidia/nv.c")
		if string(afterNVC) != sample620NVC {
			t.Fatalf("nv.c was modified despite failing anchor validation in nv-pci.c")
		}
	})

	t.Run("missing_runtime_suspend", func(t *testing.T) {
		fh := sys.NewFakeHost()
		tree := "/tmp/tree-missing-rt"
		broken := strings.Replace(sample580NVC, "nv_pmops_runtime_suspend", "nv_pmops_other", 1)
		fh.AddFile(tree+"/nvidia/nv.c", broken)
		fh.AddFile(tree+"/nvidia/nv-pci.c", sample580NVPciC)

		err := ApplyVirtfnPMShutdownGuard(fh, tree)
		if err == nil || !strings.Contains(err.Error(), "nv_pmops_runtime_suspend") {
			t.Fatalf("expected error naming nv_pmops_runtime_suspend, got %v", err)
		}
	})

	t.Run("refuses_symlink_target", func(t *testing.T) {
		fh := sys.NewFakeHost()
		tree := "/tmp/tree-symlink"
		fh.AddFile("/etc/outside.c", sample620NVC)
		fh.AddSymlink(tree+"/nvidia/nv.c", "/etc/outside.c")
		fh.AddFile(tree+"/nvidia/nv-pci.c", sample620NVPciC)

		err := ApplyVirtfnPMShutdownGuard(fh, tree)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink refusal, got %v", err)
		}
	})
}

func TestPrepareAppliesVirtfnPMShutdownGuardBeforeKbuild(t *testing.T) {
	fh := setupFakeDriverHost(t, "6.14.4-2-cachyos", "620.70.04", ".ko")
	baseExec := fh.ExecEnvHandler
	var sawNVCGuard, sawNVPciGuard bool
	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			if b, err := fh.ReadFile(filepath.Join(dir, "nvidia", "nv.c")); err == nil {
				s := string(b)
				sawNVCGuard = strings.Contains(s, "return -EBUSY;") && strings.Contains(s, "return NV_OK;")
			}
			if b, err := fh.ReadFile(filepath.Join(dir, "nvidia", "nv-pci.c")); err == nil {
				sawNVPciGuard = strings.Contains(string(b), "if (pci_dev->is_virtfn)")
			}
		}
		return baseExec(env, dir, name, args)
	}

	cfg := config.Default()
	_, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:        cfg,
		DriverVersion: "620.70.04",
		Patcher:       &fakePatcher{},
	})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if !sawNVCGuard || !sawNVPciGuard {
		t.Fatalf("expected virtfn PM/shutdown guard applied before kbuild (nv.c=%v nv-pci.c=%v)", sawNVCGuard, sawNVPciGuard)
	}
}
