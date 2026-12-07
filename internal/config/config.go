package config

import (
	"bytes"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
)

// HostDisplayMode configures host console and desktop support on the boot display GPU.
type HostDisplayMode string

const (
	HostDisplayOff     HostDisplayMode = "off"
	HostDisplayConsole HostDisplayMode = "console"
	HostDisplayDesktop HostDisplayMode = "desktop"
)

// SchedulerPolicy selects the NVIDIA vGPU scheduling policy.
type SchedulerPolicy string

const (
	SchedBestEffort SchedulerPolicy = "best-effort"
	SchedEqualShare SchedulerPolicy = "equal-share"
	SchedFixedShare SchedulerPolicy = "fixed-share"
)

// FRLMode controls the best-effort frame-rate limiter.
type FRLMode string

const (
	FRLDefault FRLMode = "default"
	FRLOff     FRLMode = "off"
)

// P2P mode constants for opt-in host Type 2 BAR1 peer-to-peer support.
const (
	P2POff   = "off"
	P2POn    = "on"
	P2PCross = "cross"
)

// VFBAR1 mode constants for zero-patch VF Resizable BAR (ReBAR) override.
const (
	VFBAR1Auto = "auto"
	VFBAR1Off  = "off"
)

// NormalizeP2P validates and normalizes a P2P mode string ("", "off", "on", "cross").
// Empty input normalizes to "off".
func NormalizeP2P(val string) (string, error) {
	lv := strings.ToLower(strings.TrimSpace(val))
	switch lv {
	case "", P2POff:
		return P2POff, nil
	case P2POn:
		return P2POn, nil
	case P2PCross:
		return P2PCross, nil
	default:
		return "", fmt.Errorf("p2p must be off, on, or cross (got %q)", val)
	}
}

// NormalizeVFBAR1 validates and normalizes a VF BAR1 ReBAR setting.
// Accepts "" -> "auto", "auto", "off", or power-of-two sizes from 64m to 32g
// (e.g. "64m", "256m", "4g", "32g", or raw MiB integers 64..32768).
// Returns the canonical lowercase string and sizeMiB (0 for auto/off).
func NormalizeVFBAR1(val string) (string, uint64, error) {
	lv := strings.ToLower(strings.TrimSpace(val))
	switch lv {
	case "", VFBAR1Auto:
		return VFBAR1Auto, 0, nil
	case VFBAR1Off:
		return VFBAR1Off, 0, nil
	}

	var (
		numStr  string
		isGiB   bool
		sizeMiB uint64
	)
	switch {
	case strings.HasSuffix(lv, "g"):
		numStr = strings.TrimSuffix(lv, "g")
		isGiB = true
	case strings.HasSuffix(lv, "m"):
		numStr = strings.TrimSuffix(lv, "m")
	default:
		numStr = lv
	}

	n, err := parseStrictPositiveInt(numStr)
	if err != nil {
		return "", 0, fmt.Errorf("vf_bar1 must be auto, off, or a power-of-two size 64m..32g (got %q)", val)
	}
	if isGiB {
		if n < 1 || n > 32 {
			return "", 0, fmt.Errorf("vf_bar1 must be between 64m and 32g (got %q)", val)
		}
		sizeMiB = uint64(n) * 1024
	} else {
		if n < 64 || n > 32768 {
			return "", 0, fmt.Errorf("vf_bar1 must be between 64m and 32g (got %q)", val)
		}
		sizeMiB = uint64(n)
	}
	if sizeMiB&(sizeMiB-1) != 0 {
		return "", 0, fmt.Errorf("vf_bar1 must be a power-of-two size 64m..32g (got %q)", val)
	}
	if sizeMiB >= 1024 {
		return fmt.Sprintf("%dg", sizeMiB/1024), sizeMiB, nil
	}
	return fmt.Sprintf("%dm", sizeMiB), sizeMiB, nil
}

// Config holds the parsed /etc/geforce-sriov/config settings.
type Config struct {
	BDFs              []devices.BDF
	VFs               int // global default (0 = unset -> devices.DefaultVFs)
	VFsPerCard        map[devices.BDF]int
	Type              int // optional global type default (0 = unset)
	TypePerCard       map[devices.BDF]int
	VFTypesPerCard    map[devices.BDF][]int
	Scheduler         SchedulerPolicy // global default ("best-effort")
	SchedulerPerCard  map[devices.BDF]SchedulerPolicy
	FRL               FRLMode // optional global default ("default")
	FRLPerCard        map[devices.BDF]FRLMode
	VFBAR1            string // global default ("auto": auto|off|64m..32g)
	VFBAR1PerCard     map[devices.BDF]string
	ForcePerCard      map[devices.BDF]devices.MechMask
	ARI               bool            // default true
	MSIX              bool            // default true
	HostDisplay       HostDisplayMode // default "off" (off|console|desktop)
	HostCUDA          bool            // default false
	P2P               string          // default "on" per D-DEFAULT-DC-WS (off|on|cross)
	LiveMigration     bool            // default true per D-DEFAULT-DC-WS
	DCUnlocks         bool            // default true per D-DEFAULT-DC-WS
	TensorFP32        bool            // default true per D-DEFAULT-DC-WS (Ampere/Ada 2x FP32-accumulate Tensor Core unlock)
	BlackwellMIG      bool            // default true per D-DEFAULT-DC-WS (R620+ Blackwell Universal MIG)
	OpenCScheduler    bool            // default false (zero-timer binary scheduler/nopmudis edit; set openc_scheduler=on for open-C cprm-nostall-nvc.patch)
	D3ColdOff         bool            // d3cold=off
	GuestTools        bool            // default true
	GuestToolsStorage string          // default "local"
	SRIOVManage       string          // default "/usr/lib/nvidia/sriov-manage"
}

// Default returns a Config initialized with all documented D-DEFAULT-DC-WS defaults.
func Default() Config {
	return Config{
		VFsPerCard:        make(map[devices.BDF]int),
		TypePerCard:       make(map[devices.BDF]int),
		VFTypesPerCard:    make(map[devices.BDF][]int),
		Scheduler:         SchedBestEffort,
		SchedulerPerCard:  make(map[devices.BDF]SchedulerPolicy),
		FRL:               FRLDefault,
		FRLPerCard:        make(map[devices.BDF]FRLMode),
		VFBAR1:            VFBAR1Auto,
		VFBAR1PerCard:     make(map[devices.BDF]string),
		ForcePerCard:      make(map[devices.BDF]devices.MechMask),
		ARI:               true,
		MSIX:              true,
		HostDisplay:       HostDisplayOff,
		HostCUDA:          false,
		P2P:               P2POn,
		LiveMigration:     true,
		DCUnlocks:         true,
		TensorFP32:        true,
		BlackwellMIG:      true,
		OpenCScheduler:    false,
		GuestTools:        true,
		GuestToolsStorage: DefaultStorage,
		SRIOVManage:       DefaultSRIOVTool,
	}
}

// ParseResult holds a parsed Config together with non-fatal homelab warnings
// (D192: unknown keys, whitespace/CRLF normalization, inline comments, BDF case/short forms).
type ParseResult struct {
	Config   Config
	Warnings []string
}

// ParseReader reads up to MaxConfigBytes+1 from r and parses it with Parse.
func ParseReader(r io.Reader) (ParseResult, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxConfigBytes+1))
	if err != nil {
		return ParseResult{}, err
	}
	return Parse(data)
}

// Parse reads /etc/geforce-sriov/config (0.5.x & 0.6.0 compatible).
// Forgiving reader (D192): trims whitespace, accepts CRLF and inline comments,
// normalizes BDFs to canonical lowercase, warns on unknown keys instead of failing.
// Rejects only genuinely broken syntax (size limit, NUL, missing '=', duplicate key, invalid value).
func Parse(data []byte) (ParseResult, error) {
	if len(data) > MaxConfigBytes {
		return ParseResult{}, fmt.Errorf("config exceeds %d bytes", MaxConfigBytes)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return ParseResult{}, fmt.Errorf("config contains NUL byte")
	}

	cfg := Default()
	var warnings []string
	warnCRLF := false
	warnSpace := false
	seenKeys := make(map[string]int)
	var legacy legacyDisplayState

	lines := strings.Split(string(data), "\n")
	for idx, raw := range lines {
		lineNo := idx + 1
		if strings.HasSuffix(raw, "\r") {
			raw = strings.TrimSuffix(raw, "\r")
			if !warnCRLF {
				warnCRLF = true
				warnings = append(warnings, "config uses CRLF line endings; will normalize to LF on write")
			}
		}
		if strings.ContainsRune(raw, '\r') {
			return ParseResult{}, fmt.Errorf("line %d: unexpected CR character", lineNo)
		}

		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		// Strip inline '#' comment if present (not allowed by hook/gs_hook.c; warn so Format normalizes).
		if hashIdx := strings.IndexByte(trimmed, '#'); hashIdx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:hashIdx])
			warnings = append(warnings, fmt.Sprintf("line %d: stripped inline comment (will omit on write)", lineNo))
			if trimmed == "" {
				continue
			}
		}

		if trimmed != raw && !warnSpace {
			warnSpace = true
			warnings = append(warnings, "config contains leading/trailing whitespace; will normalize on write")
		}

		rawKey, rawVal, hasEq := strings.Cut(trimmed, "=")
		if !hasEq {
			return ParseResult{}, fmt.Errorf("line %d: expected key=value", lineNo)
		}
		key := strings.TrimSpace(rawKey)
		val := strings.TrimSpace(rawVal)
		if (key != rawKey || val != rawVal) && !warnSpace {
			warnSpace = true
			warnings = append(warnings, "config contains whitespace around '='; will normalize on write")
		}
		if key == "" {
			return ParseResult{}, fmt.Errorf("line %d: empty key", lineNo)
		}
		if val == "" {
			return ParseResult{}, fmt.Errorf("line %d: empty value for key %q", lineNo, key)
		}

		// Canonicalize key and detect per-card keys.
		normKey, cardBDF, isPerCard, keyWarns, err := normalizeKey(key, lineNo)
		if err != nil {
			return ParseResult{}, err
		}
		warnings = append(warnings, keyWarns...)

		if prev, dup := seenKeys[normKey]; dup {
			return ParseResult{}, fmt.Errorf("line %d: duplicate key %q (first seen on line %d)", lineNo, normKey, prev)
		}
		seenKeys[normKey] = lineNo

		if isPerCard {
			prefix, _, _ := strings.Cut(normKey, ".")
			if err := applyPerCardKey(&cfg, prefix, cardBDF, val, lineNo, &warnings); err != nil {
				return ParseResult{}, err
			}
			continue
		}

		if err := applyGlobalKey(&cfg, normKey, val, lineNo, &warnings, &legacy); err != nil {
			return ParseResult{}, err
		}
	}

	// Migrate legacy 0.4.x/0.5.x display= + host_desktop= keys into 3-state host_display=.
	if legacy.sawDisplay || legacy.sawDesktop {
		if legacy.sawHostDisplay {
			warnings = append(warnings, fmt.Sprintf("legacy display/host_desktop keys ignored in favor of host_display=%s", cfg.HostDisplay))
		} else {
			var mapped HostDisplayMode
			switch {
			case legacy.displayVal == "boot-gpu" && legacy.desktopOn:
				mapped = HostDisplayDesktop
			case legacy.displayVal == "boot-gpu":
				mapped = HostDisplayConsole
			default:
				mapped = HostDisplayOff
			}
			cfg.HostDisplay = mapped
			if legacy.displayVal != "boot-gpu" && legacy.desktopOn {
				warnings = append(warnings, "legacy host_desktop=on with display=off mapped to host_display=off (use host_display=desktop to enable host desktop on the boot GPU)")
			} else {
				warnings = append(warnings, fmt.Sprintf("migrated legacy display/host_desktop config to host_display=%s (will write host_display=%s on next setup)", mapped, mapped))
			}
		}
	}

	// Warn (do not fail; D192) if per-card keys reference a BDF not listed in bdfs.
	if len(cfg.BDFs) > 0 {
		warnUnselected := func(prefix string, bdf devices.BDF) {
			if !cfg.HasCard(bdf) {
				warnings = append(warnings, fmt.Sprintf("key %s.%s refers to unselected card %s (not in bdfs)", prefix, bdf, bdf))
			}
		}
		for b := range cfg.VFsPerCard {
			warnUnselected("vfs", b)
		}
		for b := range cfg.TypePerCard {
			warnUnselected("type", b)
		}
		for b := range cfg.VFTypesPerCard {
			warnUnselected("vf_types", b)
		}
		for b := range cfg.SchedulerPerCard {
			warnUnselected("scheduler", b)
		}
		for b := range cfg.FRLPerCard {
			warnUnselected("frame_rate_cap", b)
		}
		for b := range cfg.VFBAR1PerCard {
			warnUnselected("vf_bar1", b)
		}
		for b := range cfg.ForcePerCard {
			warnUnselected("force", b)
		}
	}

	return ParseResult{Config: cfg, Warnings: warnings}, nil
}

func normalizeKey(key string, lineNo int) (normKey string, cardBDF devices.BDF, isPerCard bool, warns []string, err error) {
	lower := strings.ToLower(key)
	if lower != key && !strings.Contains(key, ".") {
		warns = append(warns, fmt.Sprintf("line %d: normalized key %q to %q", lineNo, key, lower))
	}

	// Check per-card prefixes before global aliases.
	if prefix, rawAddr, hasDot := strings.Cut(key, "."); hasDot {
		lp := strings.ToLower(prefix)
		switch lp {
		case "vfs", "type", "vf_types", "scheduler", "frame_rate_cap", "vf_bar1", "force":
			bdf, err := devices.ParsePF(rawAddr)
			if err != nil {
				return "", devices.BDF{}, false, nil, fmt.Errorf("line %d: invalid PF address in key %q: %w", lineNo, key, err)
			}
			canon := bdf.String()
			if rawAddr != canon {
				warns = append(warns, fmt.Sprintf("line %d: normalized BDF %q to %q", lineNo, rawAddr, canon))
			}
			return lp + "." + canon, bdf, true, warns, nil
		}
	}

	// Backward-compatible / convenience global aliases.
	switch lower {
	case "devices":
		warns = append(warns, fmt.Sprintf("line %d: alias %q mapped to %q", lineNo, key, "bdfs"))
		return "bdfs", devices.BDF{}, false, warns, nil
	case "laptop_d3cold":
		warns = append(warns, fmt.Sprintf("line %d: alias %q mapped to %q", lineNo, key, "d3cold"))
		return "d3cold", devices.BDF{}, false, warns, nil
	}

	return lower, devices.BDF{}, false, warns, nil
}

func parseOnOff(key, val string, lineNo int, warnings *[]string) (bool, error) {
	lv := strings.ToLower(val)
	if lv != val {
		*warnings = append(*warnings, fmt.Sprintf("line %d: normalized %s=%q to %q", lineNo, key, val, lv))
	}
	switch lv {
	case "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("line %d: %s must be on or off (got %q)", lineNo, key, val)
	}
}

func parseVFsInt(key, val string, lineNo int) (int, error) {
	n, err := parseStrictPositiveInt(val)
	if err != nil || n < 1 || n > devices.VFsMax {
		return 0, fmt.Errorf("line %d: %s must be 1..%d (got %q)", lineNo, key, devices.VFsMax, val)
	}
	return n, nil
}

func parseTypeID(key, val string, lineNo int) (int, error) {
	n, err := parseStrictPositiveInt(val)
	if err != nil || n < 1 || n > 999999 {
		return 0, fmt.Errorf("line %d: %s must be a vGPU type ID from 1 to 999999 (got %q)", lineNo, key, val)
	}
	return n, nil
}

func parseStrictPositiveInt(s string) (int, error) {
	if s == "" || s[0] < '1' || s[0] > '9' {
		return 0, fmt.Errorf("invalid integer %q", s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("invalid integer %q", s)
		}
	}
	return strconv.Atoi(s)
}

func parseScheduler(key, val string, lineNo int, warnings *[]string) (SchedulerPolicy, error) {
	lv := strings.ToLower(val)
	if lv != val {
		*warnings = append(*warnings, fmt.Sprintf("line %d: normalized %s=%q to %q", lineNo, key, val, lv))
	}
	switch SchedulerPolicy(lv) {
	case SchedBestEffort, SchedEqualShare, SchedFixedShare:
		return SchedulerPolicy(lv), nil
	default:
		return "", fmt.Errorf("line %d: %s must be best-effort, equal-share, or fixed-share (got %q)", lineNo, key, val)
	}
}

func parseFRL(key, val string, lineNo int, warnings *[]string) (FRLMode, error) {
	lv := strings.ToLower(val)
	if lv != val {
		*warnings = append(*warnings, fmt.Sprintf("line %d: normalized %s=%q to %q", lineNo, key, val, lv))
	}
	switch FRLMode(lv) {
	case FRLDefault, FRLOff:
		return FRLMode(lv), nil
	default:
		return "", fmt.Errorf("line %d: %s must be default or off (got %q)", lineNo, key, val)
	}
}

type legacyDisplayState struct {
	sawHostDisplay bool
	sawDisplay     bool
	displayVal     string
	sawDesktop     bool
	desktopOn      bool
}

func applyGlobalKey(cfg *Config, key, val string, lineNo int, warnings *[]string, legacy *legacyDisplayState) error {
	switch key {
	case "bdfs":
		parts := strings.Split(val, ",")
		if len(parts) > devices.MaxPFs {
			return fmt.Errorf("line %d: bdfs lists %d cards (max %d)", lineNo, len(parts), devices.MaxPFs)
		}
		seen := make(map[devices.BDF]bool, len(parts))
		bdfs := make([]devices.BDF, 0, len(parts))
		for _, rawPart := range parts {
			p := strings.TrimSpace(rawPart)
			if p != rawPart {
				*warnings = append(*warnings, fmt.Sprintf("line %d: trimmed whitespace inside bdfs list", lineNo))
			}
			bdf, err := devices.ParsePF(p)
			if err != nil {
				return fmt.Errorf("line %d: bdfs: %w", lineNo, err)
			}
			if p != bdf.String() {
				*warnings = append(*warnings, fmt.Sprintf("line %d: normalized BDF %q to %q", lineNo, p, bdf.String()))
			}
			if seen[bdf] {
				return fmt.Errorf("line %d: duplicate BDF %s in bdfs", lineNo, bdf)
			}
			seen[bdf] = true
			bdfs = append(bdfs, bdf)
		}
		cfg.BDFs = bdfs
		return nil

	case "vfs":
		n, err := parseVFsInt("vfs", val, lineNo)
		if err != nil {
			return err
		}
		cfg.VFs = n
		return nil

	case "type":
		n, err := parseTypeID("type", val, lineNo)
		if err != nil {
			return err
		}
		cfg.Type = n
		return nil

	case "ari":
		b, err := parseOnOff("ari", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.ARI = b
		return nil

	case "msix":
		b, err := parseOnOff("msix", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.MSIX = b
		return nil

	case "host_display":
		lv := strings.ToLower(val)
		if lv != val {
			*warnings = append(*warnings, fmt.Sprintf("line %d: normalized host_display=%q to %q", lineNo, val, lv))
		}
		switch HostDisplayMode(lv) {
		case HostDisplayOff, HostDisplayConsole, HostDisplayDesktop:
			cfg.HostDisplay = HostDisplayMode(lv)
			legacy.sawHostDisplay = true
			return nil
		default:
			return fmt.Errorf("line %d: host_display must be off, console, or desktop (got %q)", lineNo, val)
		}

	case "display":
		lv := strings.ToLower(val)
		if lv != val {
			*warnings = append(*warnings, fmt.Sprintf("line %d: normalized display=%q to %q", lineNo, val, lv))
		}
		switch lv {
		case "off", "boot-gpu":
			legacy.sawDisplay = true
			legacy.displayVal = lv
			return nil
		default:
			return fmt.Errorf("line %d: legacy display must be boot-gpu or off (got %q); use host_display=off|console|desktop", lineNo, val)
		}

	case "host_cuda":
		b, err := parseOnOff("host_cuda", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.HostCUDA = b
		return nil

	case "p2p":
		lv := strings.ToLower(val)
		if lv != val {
			*warnings = append(*warnings, fmt.Sprintf("line %d: normalized p2p=%q to %q", lineNo, val, lv))
		}
		mode, err := NormalizeP2P(lv)
		if err != nil {
			return fmt.Errorf("line %d: %w", lineNo, err)
		}
		cfg.P2P = mode
		return nil

	case "vf_bar1":
		norm, _, err := NormalizeVFBAR1(val)
		if err != nil {
			return fmt.Errorf("line %d: %w", lineNo, err)
		}
		if norm != val {
			*warnings = append(*warnings, fmt.Sprintf("line %d: normalized vf_bar1=%q to %q", lineNo, val, norm))
		}
		cfg.VFBAR1 = norm
		return nil

	case "live_migration":
		b, err := parseOnOff("live_migration", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.LiveMigration = b
		return nil

	case "dc_unlocks":
		b, err := parseOnOff("dc_unlocks", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.DCUnlocks = b
		return nil

	case "tensor_fp32":
		b, err := parseOnOff("tensor_fp32", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.TensorFP32 = b
		return nil

	case "mig":
		b, err := parseOnOff("mig", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.BlackwellMIG = b
		return nil

	case "openc_scheduler":
		b, err := parseOnOff("openc_scheduler", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.OpenCScheduler = b
		return nil

	case "host_desktop":
		b, err := parseOnOff("host_desktop", val, lineNo, warnings)
		if err != nil {
			return err
		}
		legacy.sawDesktop = true
		legacy.desktopOn = b
		return nil

	case "d3cold":
		lv := strings.ToLower(val)
		if lv != "off" {
			return fmt.Errorf("line %d: d3cold must be off (got %q)", lineNo, val)
		}
		cfg.D3ColdOff = true
		return nil

	case "scheduler":
		p, err := parseScheduler("scheduler", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.Scheduler = p
		return nil

	case "frame_rate_cap":
		m, err := parseFRL("frame_rate_cap", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.FRL = m
		return nil

	case "guest_tools":
		b, err := parseOnOff("guest_tools", val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.GuestTools = b
		return nil

	case "guest_tools_storage":
		if strings.ContainsAny(val, " \t/") {
			return fmt.Errorf("line %d: invalid guest_tools_storage %q", lineNo, val)
		}
		cfg.GuestToolsStorage = val
		return nil

	case "sriov_manage":
		if !strings.HasPrefix(val, "/") || strings.ContainsAny(val, " \t") {
			return fmt.Errorf("line %d: sriov_manage must be an absolute path without whitespace (got %q)", lineNo, val)
		}
		cfg.SRIOVManage = val
		return nil

	default:
		// D192: unknown keys warn and are ignored rather than aborting.
		hint := ""
		if strings.Contains(key, "vf") {
			hint = " (did you mean vfs=1..32?)"
		}
		*warnings = append(*warnings, fmt.Sprintf("line %d: unknown key %q ignored%s", lineNo, key, hint))
		return nil
	}
}

func applyPerCardKey(cfg *Config, prefix string, bdf devices.BDF, val string, lineNo int, warnings *[]string) error {
	fullKey := prefix + "." + bdf.String()
	switch prefix {
	case "vfs":
		n, err := parseVFsInt(fullKey, val, lineNo)
		if err != nil {
			return err
		}
		cfg.VFsPerCard[bdf] = n
		return nil

	case "type":
		n, err := parseTypeID(fullKey, val, lineNo)
		if err != nil {
			return err
		}
		cfg.TypePerCard[bdf] = n
		return nil

	case "vf_types":
		parts := strings.Split(val, ",")
		if len(parts) == 0 || len(parts) > devices.VFsMax {
			return fmt.Errorf("line %d: %s must list 1..%d type IDs", lineNo, fullKey, devices.VFsMax)
		}
		types := make([]int, 0, len(parts))
		for _, raw := range parts {
			p := strings.TrimSpace(raw)
			if p != raw {
				*warnings = append(*warnings, fmt.Sprintf("line %d: trimmed whitespace inside %s", lineNo, fullKey))
			}
			id, err := parseTypeID(fullKey, p, lineNo)
			if err != nil {
				return err
			}
			types = append(types, id)
		}
		cfg.VFTypesPerCard[bdf] = types
		return nil

	case "scheduler":
		p, err := parseScheduler(fullKey, val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.SchedulerPerCard[bdf] = p
		return nil

	case "frame_rate_cap":
		m, err := parseFRL(fullKey, val, lineNo, warnings)
		if err != nil {
			return err
		}
		cfg.FRLPerCard[bdf] = m
		return nil

	case "vf_bar1":
		norm, _, err := NormalizeVFBAR1(val)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNo, fullKey, err)
		}
		if norm != val {
			*warnings = append(*warnings, fmt.Sprintf("line %d: normalized %s=%q to %q", lineNo, fullKey, val, norm))
		}
		cfg.VFBAR1PerCard[bdf] = norm
		return nil

	case "force":
		parts := strings.Split(val, ",")
		cleaned := make([]string, len(parts))
		for i, raw := range parts {
			p := strings.ToLower(strings.TrimSpace(raw))
			if p != raw {
				*warnings = append(*warnings, fmt.Sprintf("line %d: normalized %s value %q", lineNo, fullKey, raw))
			}
			cleaned[i] = p
		}
		mask, err := devices.ParseMechs(strings.Join(cleaned, ","))
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNo, fullKey, err)
		}
		cfg.ForcePerCard[bdf] = mask
		return nil

	default:
		return fmt.Errorf("line %d: unsupported per-card key %q", lineNo, fullKey)
	}
}

// Validate checks cross-key semantic invariants (separate from forgiving Parse).
// For boot-GPU-aware mixed-size host_display checks on multi-GPU hosts, call
// ValidateForHost.
func (c Config) Validate() error {
	return c.validate(nil, false)
}

// ValidateForHost checks cross-key semantic invariants using observed host boot
// GPU ownership so multi-GPU hosts can run host_display on the boot GPU while
// running mixed-size vf_types on a separate VM-only GPU.
func (c Config) ValidateForHost(bootBDFs map[devices.BDF]bool) error {
	return c.validate(bootBDFs, true)
}

func (c Config) validate(bootBDFs map[devices.BDF]bool, haveHost bool) error {
	switch c.HostDisplay {
	case "", HostDisplayOff, HostDisplayConsole, HostDisplayDesktop:
	default:
		return fmt.Errorf("invalid host_display mode %q (expected off, console, or desktop)", c.HostDisplay)
	}
	if _, err := NormalizeP2P(c.P2P); err != nil {
		return err
	}
	if _, _, err := NormalizeVFBAR1(c.VFBAR1); err != nil {
		return err
	}
	if len(c.VFBAR1PerCard) > 0 {
		bdfs := make([]devices.BDF, 0, len(c.VFBAR1PerCard))
		for b := range c.VFBAR1PerCard {
			bdfs = append(bdfs, b)
		}
		sort.Slice(bdfs, func(i, j int) bool { return bdfs[i].Compare(bdfs[j]) < 0 })
		for _, b := range bdfs {
			if _, _, err := NormalizeVFBAR1(c.VFBAR1PerCard[b]); err != nil {
				return fmt.Errorf("vf_bar1.%s: %w", b, err)
			}
		}
	}
	for _, bdf := range c.BDFs {
		if c.FRLFor(bdf) == FRLOff && c.SchedulerFor(bdf) != SchedBestEffort {
			return fmt.Errorf("frame_rate_cap.%s=off cannot be combined with scheduler %s (only best-effort has a frame-rate cap)", bdf, c.SchedulerFor(bdf))
		}
		if vt := c.VFTypesFor(bdf); len(vt) > 0 {
			if c.HostCUDA {
				return fmt.Errorf("vf_types.%s cannot be combined with host_cuda=on (host CUDA allocates CHID 0 and collides with mixed-size placement 0 with NV_ERR_NO_MEMORY 0x51); re-run with --host-cuda off or --vf-types %s=default", bdf, bdf)
			}
			bootConflict := false
			if haveHost {
				bootConflict = c.KeepBootDisplay() && bootBDFs[bdf]
			} else {
				bootConflict = c.KeepBootDisplay() && len(c.BDFs) == 1
			}
			if bootConflict {
				return fmt.Errorf("vf_types.%s cannot be combined with host_display=%s on the boot GPU (host display allocates CHID 0 and collides with mixed-size placement 0 with NV_ERR_NO_MEMORY 0x51); re-run with --host-display off or --vf-types %s=default", bdf, c.HostDisplay, bdf)
			}
			if c.SchedulerFor(bdf) == SchedFixedShare {
				return fmt.Errorf("vf_types.%s cannot be combined with scheduler=fixed-share (NVIDIA forbids fixed-share in heterogeneous mixed-size mode); re-run with --scheduler %s=best-effort or --vf-types %s=default", bdf, bdf, bdf)
			}
			if vfs := c.VFsFor(bdf); len(vt) > vfs {
				return fmt.Errorf("vf_types.%s specifies %d types, exceeding vfs.%s=%d", bdf, len(vt), bdf, vfs)
			}
		}
	}
	return nil
}

// Format serializes Config in strict canonical format 100% compatible with hook/gs_hook.c:
// lowercase BDFs, no spaces around '=', LF endings, deterministic key order, <= 128 keys, <= 65536 bytes.
func Format(cfg Config) ([]byte, error) {
	var lines []string
	add := func(k, v string) error {
		if k == "" || v == "" {
			return fmt.Errorf("cannot format empty key/value (%q=%q)", k, v)
		}
		for i := 0; i < len(k); i++ {
			c := k[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == ':') {
				return fmt.Errorf("invalid canonical key %q", k)
			}
		}
		if strings.ContainsAny(v, " \t\r\n\v\f\x00") {
			return fmt.Errorf("invalid whitespace in value for key %q: %q", k, v)
		}
		lines = append(lines, k+"="+v)
		return nil
	}

	if len(cfg.BDFs) > 0 {
		if len(cfg.BDFs) > devices.MaxPFs {
			return nil, fmt.Errorf("too many BDFs (%d > %d)", len(cfg.BDFs), devices.MaxPFs)
		}
		seen := make(map[devices.BDF]bool, len(cfg.BDFs))
		parts := make([]string, 0, len(cfg.BDFs))
		for _, b := range cfg.BDFs {
			if b.Func != 0 {
				return nil, fmt.Errorf("bdfs entry %s must be function 0", b)
			}
			if seen[b] {
				return nil, fmt.Errorf("duplicate BDF %s in bdfs", b)
			}
			seen[b] = true
			parts = append(parts, b.String())
		}
		if err := add("bdfs", strings.Join(parts, ",")); err != nil {
			return nil, err
		}
	}

	onOff := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}

	if err := add("ari", onOff(cfg.ARI)); err != nil {
		return nil, err
	}
	if err := add("host_cuda", onOff(cfg.HostCUDA)); err != nil {
		return nil, err
	}
	hd := cfg.HostDisplay
	if hd == "" {
		hd = HostDisplayOff
	}
	if hd != HostDisplayOff && hd != HostDisplayConsole && hd != HostDisplayDesktop {
		return nil, fmt.Errorf("invalid host_display mode %q", hd)
	}
	if err := add("host_display", string(hd)); err != nil {
		return nil, err
	}
	if err := add("msix", onOff(cfg.MSIX)); err != nil {
		return nil, err
	}
	p2pMode, err := NormalizeP2P(cfg.P2P)
	if err != nil {
		return nil, err
	}
	if err := add("p2p", p2pMode); err != nil {
		return nil, err
	}
	vfbar1Mode, _, err := NormalizeVFBAR1(cfg.VFBAR1)
	if err != nil {
		return nil, err
	}
	if err := add("vf_bar1", vfbar1Mode); err != nil {
		return nil, err
	}
	if err := add("live_migration", onOff(cfg.LiveMigration)); err != nil {
		return nil, err
	}
	if err := add("dc_unlocks", onOff(cfg.DCUnlocks)); err != nil {
		return nil, err
	}
	if err := add("tensor_fp32", onOff(cfg.TensorFP32)); err != nil {
		return nil, err
	}
	if err := add("mig", onOff(cfg.BlackwellMIG)); err != nil {
		return nil, err
	}
	if err := add("openc_scheduler", onOff(cfg.OpenCScheduler)); err != nil {
		return nil, err
	}
	if cfg.D3ColdOff {
		if err := add("d3cold", "off"); err != nil {
			return nil, err
		}
	}
	if cfg.VFs != 0 {
		if cfg.VFs < 1 || cfg.VFs > devices.VFsMax {
			return nil, fmt.Errorf("vfs %d out of range 1..%d", cfg.VFs, devices.VFsMax)
		}
		if err := add("vfs", strconv.Itoa(cfg.VFs)); err != nil {
			return nil, err
		}
	}
	if cfg.Type != 0 {
		if cfg.Type < 1 || cfg.Type > 999999 {
			return nil, fmt.Errorf("type %d out of range 1..999999", cfg.Type)
		}
		if err := add("type", strconv.Itoa(cfg.Type)); err != nil {
			return nil, err
		}
	}
	if cfg.Scheduler != "" && cfg.Scheduler != SchedBestEffort {
		if cfg.Scheduler != SchedEqualShare && cfg.Scheduler != SchedFixedShare {
			return nil, fmt.Errorf("invalid scheduler %q", cfg.Scheduler)
		}
		if err := add("scheduler", string(cfg.Scheduler)); err != nil {
			return nil, err
		}
	}
	if cfg.FRL == FRLOff {
		if err := add("frame_rate_cap", string(FRLOff)); err != nil {
			return nil, err
		}
	}
	if !cfg.GuestTools {
		if err := add("guest_tools", "off"); err != nil {
			return nil, err
		}
	}
	if cfg.GuestToolsStorage != "" && cfg.GuestToolsStorage != DefaultStorage {
		if err := add("guest_tools_storage", cfg.GuestToolsStorage); err != nil {
			return nil, err
		}
	}
	if cfg.SRIOVManage != "" && cfg.SRIOVManage != DefaultSRIOVTool {
		if !strings.HasPrefix(cfg.SRIOVManage, "/") {
			return nil, fmt.Errorf("sriov_manage %q must be an absolute path", cfg.SRIOVManage)
		}
		if err := add("sriov_manage", cfg.SRIOVManage); err != nil {
			return nil, err
		}
	}

	// Deterministic sorted per-card keys.
	cardSet := make(map[devices.BDF]struct{})
	for b := range cfg.VFsPerCard {
		cardSet[b] = struct{}{}
	}
	for b := range cfg.TypePerCard {
		cardSet[b] = struct{}{}
	}
	for b := range cfg.VFTypesPerCard {
		cardSet[b] = struct{}{}
	}
	for b := range cfg.SchedulerPerCard {
		cardSet[b] = struct{}{}
	}
	for b := range cfg.FRLPerCard {
		cardSet[b] = struct{}{}
	}
	for b := range cfg.VFBAR1PerCard {
		cardSet[b] = struct{}{}
	}
	for b := range cfg.ForcePerCard {
		cardSet[b] = struct{}{}
	}
	cards := make([]devices.BDF, 0, len(cardSet))
	for b := range cardSet {
		cards = append(cards, b)
	}
	sort.Slice(cards, func(i, j int) bool { return cards[i].Compare(cards[j]) < 0 })

	for _, b := range cards {
		if b.Func != 0 {
			return nil, fmt.Errorf("per-card key address %s must be function 0", b)
		}
		addr := b.String()
		if v, ok := cfg.VFsPerCard[b]; ok && v != 0 {
			if v < 1 || v > devices.VFsMax {
				return nil, fmt.Errorf("vfs.%s=%d out of range 1..%d", addr, v, devices.VFsMax)
			}
			if err := add("vfs."+addr, strconv.Itoa(v)); err != nil {
				return nil, err
			}
		}
		if t, ok := cfg.TypePerCard[b]; ok && t != 0 {
			if t < 1 || t > 999999 {
				return nil, fmt.Errorf("type.%s=%d out of range 1..999999", addr, t)
			}
			if err := add("type."+addr, strconv.Itoa(t)); err != nil {
				return nil, err
			}
		}
		if vt, ok := cfg.VFTypesPerCard[b]; ok && len(vt) > 0 {
			if len(vt) > devices.VFsMax {
				return nil, fmt.Errorf("vf_types.%s has %d entries (max %d)", addr, len(vt), devices.VFsMax)
			}
			parts := make([]string, len(vt))
			for i, id := range vt {
				if id < 1 || id > 999999 {
					return nil, fmt.Errorf("vf_types.%s[%d]=%d out of range", addr, i, id)
				}
				parts[i] = strconv.Itoa(id)
			}
			if err := add("vf_types."+addr, strings.Join(parts, ",")); err != nil {
				return nil, err
			}
		}
		if s, ok := cfg.SchedulerPerCard[b]; ok && s != "" {
			if s != SchedBestEffort && s != SchedEqualShare && s != SchedFixedShare {
				return nil, fmt.Errorf("invalid scheduler.%s=%q", addr, s)
			}
			if err := add("scheduler."+addr, string(s)); err != nil {
				return nil, err
			}
		}
		if f, ok := cfg.FRLPerCard[b]; ok && f != "" {
			if f != FRLDefault && f != FRLOff {
				return nil, fmt.Errorf("invalid frame_rate_cap.%s=%q", addr, f)
			}
			if err := add("frame_rate_cap."+addr, string(f)); err != nil {
				return nil, err
			}
		}
		if vb, ok := cfg.VFBAR1PerCard[b]; ok && vb != "" {
			norm, _, err := NormalizeVFBAR1(vb)
			if err != nil {
				return nil, fmt.Errorf("vf_bar1.%s: %w", addr, err)
			}
			if err := add("vf_bar1."+addr, norm); err != nil {
				return nil, err
			}
		}
		if m, ok := cfg.ForcePerCard[b]; ok && m != 0 {
			if err := add("force."+addr, m.String()); err != nil {
				return nil, err
			}
		}
	}

	if len(lines) > MaxConfigKeys {
		return nil, fmt.Errorf("config has %d keys (hook limit %d)", len(lines), MaxConfigKeys)
	}
	out := []byte(strings.Join(lines, "\n") + "\n")
	if len(out) > MaxConfigBytes {
		return nil, fmt.Errorf("formatted config exceeds %d bytes (%d)", MaxConfigBytes, len(out))
	}
	return out, nil
}

// FormatString formats cfg and returns it as a string.
func FormatString(cfg Config) (string, error) {
	b, err := Format(cfg)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// VFsFor returns the effective VF count for bdf (per-card -> global -> DefaultVFs).
func (c Config) VFsFor(bdf devices.BDF) int {
	if v, ok := c.VFsPerCard[bdf]; ok && v > 0 {
		return v
	}
	if c.VFs > 0 {
		return c.VFs
	}
	return devices.DefaultVFs
}

// TypeFor returns the configured vGPU type ID for bdf (per-card -> global -> 0).
func (c Config) TypeFor(bdf devices.BDF) int {
	if t, ok := c.TypePerCard[bdf]; ok && t > 0 {
		return t
	}
	return c.Type
}

// VFTypesFor returns the mixed-size VF type list for bdf, if configured.
func (c Config) VFTypesFor(bdf devices.BDF) []int {
	vt := c.VFTypesPerCard[bdf]
	if len(vt) == 0 {
		return nil
	}
	out := make([]int, len(vt))
	copy(out, vt)
	return out
}

// SchedulerFor returns the effective scheduler policy for bdf.
func (c Config) SchedulerFor(bdf devices.BDF) SchedulerPolicy {
	if s, ok := c.SchedulerPerCard[bdf]; ok && s != "" {
		return s
	}
	if c.Scheduler != "" {
		return c.Scheduler
	}
	return SchedBestEffort
}

// FRLFor returns the effective frame-rate cap setting for bdf.
func (c Config) FRLFor(bdf devices.BDF) FRLMode {
	if f, ok := c.FRLPerCard[bdf]; ok && f != "" {
		return f
	}
	if c.FRL != "" {
		return c.FRL
	}
	return FRLDefault
}

// VFBAR1For returns the normalized effective VF BAR1 ReBAR policy for bdf
// ("auto", "off", or a canonical power-of-two size such as "4g").
func (c Config) VFBAR1For(bdf devices.BDF) string {
	if v, ok := c.VFBAR1PerCard[bdf]; ok && strings.TrimSpace(v) != "" {
		if norm, _, err := NormalizeVFBAR1(v); err == nil {
			return norm
		}
		return strings.ToLower(strings.TrimSpace(v))
	}
	if strings.TrimSpace(c.VFBAR1) != "" {
		if norm, _, err := NormalizeVFBAR1(c.VFBAR1); err == nil {
			return norm
		}
		return strings.ToLower(strings.TrimSpace(c.VFBAR1))
	}
	return VFBAR1Auto
}

// VFBAR1Enabled reports whether VF BAR1 ReBAR override is active for bdf.
func (c Config) VFBAR1Enabled(bdf devices.BDF) bool {
	return c.VFBAR1For(bdf) != VFBAR1Off
}

// VFParam represents a single key=value parameter written to a VF's
// nvidia/vgpu_params sysfs attribute or injected via nvidia_vgpu_vfio's
// default_vgpu_params module parameter.
type VFParam struct {
	Key   string
	Value string
}

const (
	vfParamFRLKey          = "frame_rate_limiter"
	vfParamFRLOff          = "0"
	vfParamLinuxIntOptKey  = "linux_interrupt_optimization"
	vfParamLinuxIntOptOn   = "1"
	vfParamBAR1OverrideKey = "override_bar1_size"
	vfParamBAR1OverrideOn  = "1"
)

// VFParamsForCard returns the deterministic, key-sorted list of nvidia/vgpu_params
// entries configured for card pf. Always includes linux_interrupt_optimization=1
// (enables Linux guest RM interrupt event FDs; ignored safely by Windows guests).
func (c Config) VFParamsForCard(pf devices.BDF) []VFParam {
	params := []VFParam{
		{Key: vfParamLinuxIntOptKey, Value: vfParamLinuxIntOptOn},
	}
	if c.FRLFor(pf) == FRLOff {
		params = append(params, VFParam{Key: vfParamFRLKey, Value: vfParamFRLOff})
	}
	if c.VFBAR1Enabled(pf) {
		params = append(params, VFParam{Key: vfParamBAR1OverrideKey, Value: vfParamBAR1OverrideOn})
	}
	sort.Slice(params, func(i, j int) bool { return params[i].Key < params[j].Key })
	return params
}

// FormatVFParams composes params in deterministic key order as "k1=v1,k2=v2"
// without a trailing newline, or "" if params contains no valid entries.
func FormatVFParams(params []VFParam) string {
	if len(params) == 0 {
		return ""
	}
	merged := make(map[string]string, len(params))
	for _, p := range params {
		k := strings.TrimSpace(p.Key)
		if k == "" {
			continue
		}
		merged[k] = strings.TrimSpace(p.Value)
	}
	if len(merged) == 0 {
		return ""
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + merged[k]
	}
	return strings.Join(parts, ",")
}

// FormatDefaultVGPUParams builds the nvidia_vgpu_vfio default_vgpu_params string
// across all selected cards with configured VF parameters ("bdf=k1=v1,k2=v2;..."),
// or "" if no selected card needs any VF parameters.
func (c Config) FormatDefaultVGPUParams() string {
	var clauses []string
	for _, bdf := range c.BDFs {
		payload := FormatVFParams(c.VFParamsForCard(bdf))
		if payload == "" {
			continue
		}
		clauses = append(clauses, bdf.String()+"="+payload)
	}
	return strings.Join(clauses, ";")
}

// HasAnyVFParams reports whether any selected card requires vgpu_params.
func (c Config) HasAnyVFParams() bool {
	for _, bdf := range c.BDFs {
		if len(c.VFParamsForCard(bdf)) > 0 {
			return true
		}
	}
	return false
}

// HasAnyExplicitVFTypes reports whether any selected card has an explicit
// configured vGPU type (type=<id>, type.<bdf>=<id>, or vf_types.<bdf>=...).
func (c Config) HasAnyExplicitVFTypes() bool {
	for _, bdf := range c.BDFs {
		if c.TypeFor(bdf) > 0 || len(c.VFTypesFor(bdf)) > 0 {
			return true
		}
	}
	return false
}

// ForceFor returns the D194 forced mechanism bitmask for bdf.
func (c Config) ForceFor(bdf devices.BDF) devices.MechMask {
	return c.ForcePerCard[bdf]
}

// HasCard reports whether bdf is in the selected BDFs list.
func (c Config) HasCard(bdf devices.BDF) bool {
	for _, b := range c.BDFs {
		if b == bdf {
			return true
		}
	}
	return false
}

// KeepBootDisplay reports whether the host keeps console/KMS on the boot GPU
// (host_display=console or host_display=desktop).
func (c Config) KeepBootDisplay() bool {
	return c.HostDisplay == HostDisplayConsole || c.HostDisplay == HostDisplayDesktop
}

// WantHostDesktop reports whether host X11/Wayland/OpenGL/Vulkan desktop
// libraries should be installed on the boot GPU (host_display=desktop).
func (c Config) WantHostDesktop() bool {
	return c.HostDisplay == HostDisplayDesktop
}

// HostUseOn reports whether the host itself uses bdf (host CUDA on any card,
// or host display when bdf is the boot GPU).
func (c Config) HostUseOn(_ devices.BDF, isBootGPU bool) bool {
	return c.HostCUDA || (c.KeepBootDisplay() && isBootGPU)
}

// P2PMode returns the normalized P2P mode ("off", "on", or "cross"), defaulting
// empty values to "off".
func (c Config) P2PMode() string {
	mode, err := NormalizeP2P(c.P2P)
	if err != nil {
		return P2POff
	}
	return mode
}

// P2PEnabled reports whether host P2P is enabled ("on" or "cross").
func (c Config) P2PEnabled() bool {
	m := c.P2PMode()
	return m == P2POn || m == P2PCross
}
