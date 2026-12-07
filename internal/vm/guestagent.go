// SPDX-License-Identifier: MIT

package vm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// ErrGuestAgentUnavailable is returned when neither Proxmox (`qm`) nor libvirt (`virsh`)
// is available on PATH to communicate with a VM's QEMU Guest Agent.
var ErrGuestAgentUnavailable = errors.New("QEMU guest agent CLI unavailable (requires Proxmox qm or libvirt virsh)")

// GuestExecResult holds the decoded output of a command executed inside a guest VM.
type GuestExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// GuestAgent runs bounded commands inside a running VM via its hypervisor's QEMU guest agent.
type GuestAgent interface {
	Kind() HypervisorKind
	Exec(ctx context.Context, vmRef string, timeout time.Duration, path string, args ...string) (GuestExecResult, error)
}

// DetectGuestAgent returns the active hypervisor's GuestAgent implementation.
// When override is empty, it prefers Proxmox (`qm`) then libvirt (`virsh`).
func DetectGuestAgent(h sys.Host, override string) (GuestAgent, error) {
	if override != "" {
		switch strings.ToLower(strings.TrimSpace(override)) {
		case "proxmox", "pve":
			return NewProxmoxGuestAgent(h), nil
		case "libvirt", "virsh":
			return NewLibvirtGuestAgent(h), nil
		default:
			return nil, fmt.Errorf("unknown guest-agent hypervisor %q (expected proxmox or libvirt)", override)
		}
	}
	if _, err := h.LookPath("qm"); err == nil {
		return NewProxmoxGuestAgent(h), nil
	}
	if _, err := h.LookPath("virsh"); err == nil {
		return NewLibvirtGuestAgent(h), nil
	}
	return nil, ErrGuestAgentUnavailable
}

// ProxmoxGuestAgent executes commands inside a Proxmox VM via `qm guest exec`.
type ProxmoxGuestAgent struct {
	h sys.Host
}

var _ GuestAgent = (*ProxmoxGuestAgent)(nil)

// NewProxmoxGuestAgent creates a Proxmox VE QEMU guest agent client.
func NewProxmoxGuestAgent(h sys.Host) *ProxmoxGuestAgent {
	return &ProxmoxGuestAgent{h: h}
}

func (a *ProxmoxGuestAgent) Kind() HypervisorKind { return HypervisorProxmox }

type qmGuestExecResponse struct {
	ExitCode int    `json:"exitcode"`
	Exited   int    `json:"exited"`
	OutData  string `json:"out-data"`
	ErrData  string `json:"err-data"`
}

func (a *ProxmoxGuestAgent) Exec(ctx context.Context, vmRef string, timeout time.Duration, path string, args ...string) (GuestExecResult, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	timeoutSec := int(timeout.Seconds())
	if timeoutSec < 1 {
		timeoutSec = 1
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout+2*time.Second)
	defer cancel()

	cmdArgs := make([]string, 0, 7+len(args))
	cmdArgs = append(cmdArgs, "guest", "exec", vmRef, "--timeout", strconv.Itoa(timeoutSec), "--", path)
	cmdArgs = append(cmdArgs, args...)

	res, err := a.h.Run(execCtx, "qm", cmdArgs...)
	if err != nil || res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return GuestExecResult{}, fmt.Errorf("qm guest exec %s failed: %s", vmRef, msg)
	}

	trimmed := strings.TrimSpace(res.Stdout)
	var parsed qmGuestExecResponse
	if jerr := json.Unmarshal([]byte(trimmed), &parsed); jerr == nil &&
		(parsed.OutData != "" || parsed.ErrData != "" || parsed.Exited != 0) {
		return GuestExecResult{
			ExitCode: parsed.ExitCode,
			Stdout:   parsed.OutData,
			Stderr:   parsed.ErrData,
		}, nil
	}
	return GuestExecResult{
		ExitCode: 0,
		Stdout:   res.Stdout,
	}, nil
}

// LibvirtGuestAgent executes commands inside a libvirt domain via `virsh qemu-agent-command`
// (`guest-exec` followed by deadline-bounded `guest-exec-status` polling and base64 decoding).
type LibvirtGuestAgent struct {
	h            sys.Host
	pollInterval time.Duration
}

var _ GuestAgent = (*LibvirtGuestAgent)(nil)

// NewLibvirtGuestAgent creates a libvirt QEMU guest agent client.
func NewLibvirtGuestAgent(h sys.Host) *LibvirtGuestAgent {
	return &LibvirtGuestAgent{
		h:            h,
		pollInterval: 100 * time.Millisecond,
	}
}

func (a *LibvirtGuestAgent) Kind() HypervisorKind { return HypervisorLibvirt }

type qgaExecRequest struct {
	Execute   string             `json:"execute"`
	Arguments qgaExecRequestArgs `json:"arguments"`
}

type qgaExecRequestArgs struct {
	Path          string   `json:"path"`
	Arg           []string `json:"arg,omitempty"`
	CaptureOutput bool     `json:"capture-output"`
}

type qgaExecResponse struct {
	Return *struct {
		PID int `json:"pid"`
	} `json:"return"`
	Error *struct {
		Class string `json:"class"`
		Desc  string `json:"desc"`
	} `json:"error"`
}

type qgaExecStatusRequest struct {
	Execute   string                   `json:"execute"`
	Arguments qgaExecStatusRequestArgs `json:"arguments"`
}

type qgaExecStatusRequestArgs struct {
	PID int `json:"pid"`
}

type qgaExecStatusResponse struct {
	Return *struct {
		Exited   bool   `json:"exited"`
		ExitCode int    `json:"exitcode"`
		OutData  string `json:"out-data"`
		ErrData  string `json:"err-data"`
	} `json:"return"`
	Error *struct {
		Class string `json:"class"`
		Desc  string `json:"desc"`
	} `json:"error"`
}

func (a *LibvirtGuestAgent) Exec(ctx context.Context, vmRef string, timeout time.Duration, path string, args ...string) (GuestExecResult, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	poll := a.pollInterval
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout+2*time.Second)
	defer cancel()

	reqBytes, err := json.Marshal(qgaExecRequest{
		Execute: "guest-exec",
		Arguments: qgaExecRequestArgs{
			Path:          path,
			Arg:           args,
			CaptureOutput: true,
		},
	})
	if err != nil {
		return GuestExecResult{}, fmt.Errorf("marshal guest-exec request: %w", err)
	}

	runRes, err := a.h.Run(execCtx, "virsh", "qemu-agent-command", vmRef, string(reqBytes))
	if err != nil || runRes.ExitCode != 0 {
		msg := strings.TrimSpace(runRes.Stderr)
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return GuestExecResult{}, fmt.Errorf("virsh qemu-agent-command %s guest-exec failed: %s", vmRef, msg)
	}

	var startResp qgaExecResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(runRes.Stdout)), &startResp); err != nil {
		return GuestExecResult{}, fmt.Errorf("parse guest-exec response for %s: %w", vmRef, err)
	}
	if startResp.Error != nil {
		return GuestExecResult{}, fmt.Errorf("guest-exec error on %s (%s): %s", vmRef, startResp.Error.Class, startResp.Error.Desc)
	}
	if startResp.Return == nil || startResp.Return.PID <= 0 {
		return GuestExecResult{}, fmt.Errorf("guest-exec on %s returned invalid pid", vmRef)
	}

	statusReqBytes, err := json.Marshal(qgaExecStatusRequest{
		Execute:   "guest-exec-status",
		Arguments: qgaExecStatusRequestArgs{PID: startResp.Return.PID},
	})
	if err != nil {
		return GuestExecResult{}, fmt.Errorf("marshal guest-exec-status request: %w", err)
	}

	deadline := a.h.Now().Add(timeout)
	for {
		if err := execCtx.Err(); err != nil {
			return GuestExecResult{}, fmt.Errorf("guest-exec on %s timed out: %w", vmRef, err)
		}

		stRes, stErr := a.h.Run(execCtx, "virsh", "qemu-agent-command", vmRef, string(statusReqBytes))
		if stErr != nil || stRes.ExitCode != 0 {
			msg := strings.TrimSpace(stRes.Stderr)
			if msg == "" && stErr != nil {
				msg = stErr.Error()
			}
			return GuestExecResult{}, fmt.Errorf("virsh qemu-agent-command %s guest-exec-status failed: %s", vmRef, msg)
		}

		var statusResp qgaExecStatusResponse
		if err := json.Unmarshal([]byte(strings.TrimSpace(stRes.Stdout)), &statusResp); err != nil {
			return GuestExecResult{}, fmt.Errorf("parse guest-exec-status response for %s: %w", vmRef, err)
		}
		if statusResp.Error != nil {
			return GuestExecResult{}, fmt.Errorf("guest-exec-status error on %s (%s): %s", vmRef, statusResp.Error.Class, statusResp.Error.Desc)
		}
		if statusResp.Return != nil && statusResp.Return.Exited {
			outData, err := decodeQGABase64(statusResp.Return.OutData)
			if err != nil {
				return GuestExecResult{}, fmt.Errorf("decode guest stdout for %s: %w", vmRef, err)
			}
			errData, err := decodeQGABase64(statusResp.Return.ErrData)
			if err != nil {
				return GuestExecResult{}, fmt.Errorf("decode guest stderr for %s: %w", vmRef, err)
			}
			return GuestExecResult{
				ExitCode: statusResp.Return.ExitCode,
				Stdout:   outData,
				Stderr:   errData,
			}, nil
		}

		if !a.h.Now().Before(deadline) {
			return GuestExecResult{}, fmt.Errorf("guest-exec on %s did not finish within %s: %w", vmRef, timeout, context.DeadlineExceeded)
		}
		a.h.Sleep(poll)
	}
}

func decodeQGABase64(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil {
		return string(b), nil
	}
	b, err := base64.RawStdEncoding.DecodeString(raw)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
