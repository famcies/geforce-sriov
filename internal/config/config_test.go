package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
)

// assertHookCompatible mirrors hook/gs_hook.c parse_config() line-for-line so any
// drift between Go config.Format() and C hook/gs_hook.c fails unit tests immediately.
func assertHookCompatible(t *testing.T, formatted []byte) {
	t.Helper()
	if len(formatted) > MaxConfigBytes {
		t.Fatalf("hook rejects config > %d bytes (got %d)", MaxConfigBytes, len(formatted))
	}
	seen := make(map[string]bool)
	lines := strings.Split(string(formatted), "\n")
	for i, line := range lines {
		lineNo := i + 1
		if line == "" || line[0] == '#' {
			continue
		}
		for j := 0; j < len(line); j++ {
			c := line[j]
			if c == ' ' || c == '\t' || c == '\r' || c == '\v' || c == '\f' || c == 0 {
				t.Fatalf("hook rejects whitespace/NUL on line %d: %q", lineNo, line)
			}
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 || eq == len(line)-1 {
			t.Fatalf("hook rejects non key=value on line %d: %q", lineNo, line)
		}
		key := line[:eq]
		val := line[eq+1:]
		for j := 0; j < len(key); j++ {
			c := key[j]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == ':') {
				t.Fatalf("hook rejects key charset on line %d: %q", lineNo, key)
			}
		}
		if seen[key] {
			t.Fatalf("hook rejects duplicate key %q on line %d", key, lineNo)
		}
		seen[key] = true
		if len(seen) > MaxConfigKeys {
			t.Fatalf("hook rejects > %d keys", MaxConfigKeys)
		}
		if key == "bdfs" {
			parts := strings.Split(val, ",")
			if len(parts) == 0 || len(parts) > devices.MaxPFs {
				t.Fatalf("hook rejects bdfs count %d", len(parts))
			}
			for _, p := range parts {
				b, err := devices.ParseStrictBDF(p)
				if err != nil || b.Func != 0 {
					t.Fatalf("hook rejects bdfs entry %q: %v", p, err)
				}
			}
		}
		if strings.HasPrefix(key, "force.") {
			addr := strings.TrimPrefix(key, "force.")
			b, err := devices.ParseStrictBDF(addr)
			if err != nil || b.Func != 0 {
				t.Fatalf("hook rejects force key address %q: %v", addr, err)
			}
			if _, err := devices.ParseMechs(val); err != nil {
				t.Fatalf("hook rejects force value %q: %v", val, err)
			}
		}
	}
}

func TestConfigRoundTripAndHookParity(t *testing.T) {
	ada, _ := devices.ParsePF("0000:03:00.0")
	bw, _ := devices.ParsePF("0000:04:00.0")

	orig := Default()
	orig.BDFs = []devices.BDF{ada, bw}
	orig.VFs = 4
	orig.VFsPerCard[bw] = 8
	orig.TypePerCard[ada] = 943
	orig.VFTypesPerCard[bw] = []int{1519, 1519, 1521, 1521}
	orig.Scheduler = SchedBestEffort
	orig.SchedulerPerCard[bw] = SchedEqualShare
	orig.FRLPerCard[ada] = FRLOff
	orig.VFBAR1 = "4g"
	orig.VFBAR1PerCard[bw] = "256m"
	orig.ForcePerCard[bw] = devices.MechVFCount | devices.MechIdentity
	orig.HostDisplay = HostDisplayDesktop
	orig.HostCUDA = false
	orig.BlackwellMIG = true
	orig.OpenCScheduler = true
	orig.D3ColdOff = true
	orig.GuestTools = false
	orig.GuestToolsStorage = "iso-pool"
	orig.SRIOVManage = "/opt/nvidia/sriov-manage"

	if err := orig.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := orig.ValidateForHost(map[devices.BDF]bool{ada: true}); err != nil {
		t.Fatalf("ValidateForHost (boot=ada, vf_types on bw): %v", err)
	}

	formatted, err := Format(orig)
	if err != nil {
		t.Fatalf("Format: %v", err)
	}
	assertHookCompatible(t, formatted)

	res, err := Parse(formatted)
	if err != nil {
		t.Fatalf("Parse(Format): %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("canonical config produced unexpected warnings: %v", res.Warnings)
	}

	reformatted, err := Format(res.Config)
	if err != nil {
		t.Fatalf("second Format: %v", err)
	}
	if !bytes.Equal(formatted, reformatted) {
		t.Fatalf("round-trip mismatch:\n--- first ---\n%s\n--- second ---\n%s", formatted, reformatted)
	}

	// Verify effective helpers.
	if res.Config.VFsFor(ada) != 4 || res.Config.VFsFor(bw) != 8 {
		t.Fatalf("VFsFor mismatch: ada=%d bw=%d", res.Config.VFsFor(ada), res.Config.VFsFor(bw))
	}
	if res.Config.TypeFor(ada) != 943 || res.Config.TypeFor(bw) != 0 {
		t.Fatalf("TypeFor mismatch")
	}
	if res.Config.SchedulerFor(ada) != SchedBestEffort || res.Config.SchedulerFor(bw) != SchedEqualShare {
		t.Fatalf("SchedulerFor mismatch")
	}
	if res.Config.FRLFor(ada) != FRLOff || res.Config.FRLFor(bw) != FRLDefault {
		t.Fatalf("FRLFor mismatch")
	}
	if res.Config.VFBAR1For(ada) != "4g" || res.Config.VFBAR1For(bw) != "256m" || !res.Config.VFBAR1Enabled(ada) || !res.Config.VFBAR1Enabled(bw) {
		t.Fatalf("VFBAR1For mismatch: ada=%q bw=%q", res.Config.VFBAR1For(ada), res.Config.VFBAR1For(bw))
	}
	if !res.Config.BlackwellMIG || !res.Config.OpenCScheduler || !res.Config.LiveMigration || !res.Config.DCUnlocks || !res.Config.TensorFP32 {
		t.Fatalf("Wave 2C bools round-trip mismatch: %+v", res.Config)
	}
	if !res.Config.HasAnyVFParams() {
		t.Fatalf("expected HasAnyVFParams() == true")
	}
	if res.Config.ForceFor(bw) != (devices.MechIdentity | devices.MechVFCount) {
		t.Fatalf("ForceFor mismatch: %v", res.Config.ForceFor(bw))
	}
	if !res.Config.HasCard(ada) || !res.Config.HostUseOn(ada, true) || res.Config.HostUseOn(bw, false) {
		t.Fatalf("HasCard / HostUseOn mismatch")
	}
	if !res.Config.KeepBootDisplay() || !res.Config.WantHostDesktop() {
		t.Fatalf("KeepBootDisplay/WantHostDesktop mismatch for desktop")
	}
	if strings.Contains(string(formatted), "\ndisplay=") || strings.Contains(string(formatted), "host_desktop=") {
		t.Fatalf("Format must never emit legacy display= or host_desktop=:\n%s", formatted)
	}
	if !strings.Contains(string(formatted), "host_display=desktop\n") {
		t.Fatalf("Format must emit host_display=desktop:\n%s", formatted)
	}
}

func TestForgivingHomelabParseD192(t *testing.T) {
	input := strings.Join([]string{
		"  # leading indented comment",
		"  bdfs = 03:00.0, 0000:0A:00.0  # inline comment",
		"  vfs.03:00.0 = 4",
		"  type.0000:0A:00.0 = 1521",
		"  force.0A:00.0 = VFCOUNT , Identity",
		"  vf_count = 8",
		"  future_homelab_flag = yes",
		"  frame_rate_cap = off",
		"  display = off",
		"",
	}, "\r\n")

	res, err := ParseReader(strings.NewReader(input))
	if err != nil {
		t.Fatalf("forgiving Parse failed: %v", err)
	}
	if len(res.Config.BDFs) != 2 || res.Config.BDFs[0].String() != "0000:03:00.0" || res.Config.BDFs[1].String() != "0000:0a:00.0" {
		t.Fatalf("normalized BDFs = %v", res.Config.BDFs)
	}
	ada, _ := devices.ParsePF("0000:03:00.0")
	bw, _ := devices.ParsePF("0000:0a:00.0")
	if res.Config.VFsFor(ada) != 4 || res.Config.TypeFor(bw) != 1521 {
		t.Fatalf("per-card lookup failed after normalization: %+v", res.Config)
	}
	if res.Config.ForceFor(bw) != (devices.MechVFCount | devices.MechIdentity) {
		t.Fatalf("force normalized = %v", res.Config.ForceFor(bw))
	}
	if res.Config.FRLFor(ada) != FRLOff {
		t.Fatalf("global frame_rate_cap=off not applied")
	}
	// Check warnings include CRLF, unknown keys, and vf hint.
	joined := strings.Join(res.Warnings, "\n")
	for _, wantSub := range []string{"CRLF", "inline comment", "normalized BDF", "did you mean vfs", "future_homelab_flag"} {
		if !strings.Contains(joined, wantSub) {
			t.Errorf("expected warning containing %q; got:\n%s", wantSub, joined)
		}
	}

	// Formatting the forgivingly-parsed config must yield a strictly hook-compatible file.
	formatted, err := Format(res.Config)
	if err != nil {
		t.Fatalf("Format: %v", err)
	}
	assertHookCompatible(t, formatted)
}

func TestConfigAliasesAnd05xBackwardCompat(t *testing.T) {
	// Test aliases devices / laptop_d3cold + global type + 3-state host_display.
	raw := "devices=0000:03:00.0\nhost_display=console\nlaptop_d3cold=off\ntype=943\n"
	res, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse aliases: %v", err)
	}
	if len(res.Config.BDFs) != 1 || res.Config.HostDisplay != HostDisplayConsole || !res.Config.KeepBootDisplay() || res.Config.WantHostDesktop() || !res.Config.D3ColdOff || res.Config.Type != 943 {
		t.Fatalf("aliases parsed unexpectedly: %+v", res.Config)
	}
	// Formatted output uses canonical hook-compatible bdfs=, host_display=, d3cold=off.
	formatted, err := Format(res.Config)
	if err != nil {
		t.Fatalf("Format: %v", err)
	}
	if !strings.Contains(string(formatted), "bdfs=0000:03:00.0\n") || !strings.Contains(string(formatted), "host_display=console\n") || !strings.Contains(string(formatted), "d3cold=off\n") {
		t.Fatalf("expected canonical keys in formatted output:\n%s", formatted)
	}
	if strings.Contains(string(formatted), "\ndisplay=") || strings.Contains(string(formatted), "host_desktop=") {
		t.Fatalf("legacy display/host_desktop should never be written:\n%s", formatted)
	}
	assertHookCompatible(t, formatted)

	// Legacy 0.4.x/0.5.x display= + host_desktop= migration cases.
	cases := []struct {
		name     string
		in       string
		wantMode HostDisplayMode
		wantKeep bool
		wantDesk bool
	}{
		{"boot-gpu+on", "bdfs=0000:03:00.0\ndisplay=boot-gpu\nhost_desktop=on\n", HostDisplayDesktop, true, true},
		{"on+boot-gpu-reordered", "bdfs=0000:03:00.0\nhost_desktop=on\ndisplay=boot-gpu\n", HostDisplayDesktop, true, true},
		{"boot-gpu+off", "bdfs=0000:03:00.0\ndisplay=boot-gpu\nhost_desktop=off\n", HostDisplayConsole, true, false},
		{"boot-gpu-only", "bdfs=0000:03:00.0\ndisplay=boot-gpu\n", HostDisplayConsole, true, false},
		{"off+off", "bdfs=0000:03:00.0\ndisplay=off\nhost_desktop=off\n", HostDisplayOff, false, false},
		{"off+on", "bdfs=0000:03:00.0\ndisplay=off\nhost_desktop=on\n", HostDisplayOff, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Parse([]byte(tc.in))
			if err != nil {
				t.Fatalf("Parse(%s): %v", tc.name, err)
			}
			if r.Config.HostDisplay != tc.wantMode || r.Config.KeepBootDisplay() != tc.wantKeep || r.Config.WantHostDesktop() != tc.wantDesk {
				t.Fatalf("%s: got mode=%q keep=%t desk=%t, want %q/%t/%t",
					tc.name, r.Config.HostDisplay, r.Config.KeepBootDisplay(), r.Config.WantHostDesktop(), tc.wantMode, tc.wantKeep, tc.wantDesk)
			}
			if len(r.Warnings) == 0 {
				t.Fatalf("%s: expected migration warning in ParseResult.Warnings", tc.name)
			}
		})
	}
}

func TestConfigErrorsAndValidation(t *testing.T) {
	badInputs := []string{
		"not_a_kv_line\n",
		"bdfs=\n",
		"=value\n",
		"bdfs=0000:03:00.4\n",              // VF instead of PF
		"bdfs=0000:03:00.0,0000:03:00.0\n", // duplicate BDF
		"vfs=0\n",
		"vfs=33\n",
		"display=auto\n",
		"host_display=boot-gpu\n",
		"host_display=on\n",
		"ari=maybe\n",
		"tensor_fp32=maybe\n",
		"ari=on\nari=off\n", // duplicate key
		"scheduler=invalid\n",
		"sriov_manage=relative/path\n",
		"force.0000:03:00.0=bogus\n",
		"bdfs=0000:03:00.0\x00\n", // NUL byte
	}
	for _, in := range badInputs {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("Parse(%q) should have failed", in)
		}
	}

	// Oversized config (>65536 bytes).
	if _, err := Parse(bytes.Repeat([]byte("#"), MaxConfigBytes+1)); err == nil {
		t.Errorf("oversized config should fail")
	}

	// Semantic validation: invalid HostDisplay value.
	cfg := Default()
	cfg.HostDisplay = HostDisplayMode("bogus")
	if err := cfg.Validate(); err == nil {
		t.Errorf("invalid HostDisplay should fail Validate()")
	}
}

func TestStateRecordsRoundTrip(t *testing.T) {
	ada, _ := devices.ParsePF("0000:03:00.0")
	bw, _ := devices.ParsePF("0000:04:00.0")

	// 1. BuildRecord (including 0.5.1/0.6.0 fields and Extra preservation).
	br := BuildRecord{
		Kernel:              "7.0.14-16-pve",
		DriverVersion:       "620.70.04",
		ModuleSHA256:        "aaaa",
		ModuleBuildID:       "bbbb",
		StockSHA256:         "cccc",
		AdaPlacement:        true,
		AdaSlot:             true,
		DisplayIdx39:        true,
		GrCaps:              false,
		TypeTableRows:       []string{"type-table-accept", "config-accept"},
		PatchsetSHA256:      "dddd",
		PatchSpecHash:       "eeee",
		ClientAccept:        true,
		ClientAcceptSkipped: true,
		NVKMSVersion:        "620.73.04",
		LinuxPkgVersion:     "620.73.04",
		Extra:               map[string]string{"legacy_field": "kept"},
	}
	rawBR := FormatBuildRecord(br)
	parsedBR, err := ParseBuildRecord(rawBR)
	if err != nil {
		t.Fatalf("ParseBuildRecord: %v", err)
	}
	if parsedBR.DriverVersion != "620.70.04" || !parsedBR.HasTypeTableRow("config-accept") ||
		parsedBR.PatchSpecHash != "eeee" || !parsedBR.ClientAcceptSkipped || parsedBR.Extra["legacy_field"] != "kept" {
		t.Fatalf("BuildRecord round-trip mismatch: %+v", parsedBR)
	}
	// Legacy blackwell_vfcount= and type-group-seed entries in older driver-build files must be harmlessly ignored on parse.
	legacyRaw := append(append([]byte(nil), rawBR...), []byte("blackwell_vfcount=8\ntype_group_seed=1\n")...)
	legacyRaw = []byte(strings.ReplaceAll(string(legacyRaw), "type_table_rows=type-table-accept config-accept", "type_table_rows=type-table-accept config-accept type-group-seed"))
	legacyBR, err := ParseBuildRecord(legacyRaw)
	if err != nil {
		t.Fatalf("ParseBuildRecord with legacy blackwell_vfcount/type-group-seed failed: %v", err)
	}
	if _, hasLegacy := legacyBR.Extra["blackwell_vfcount"]; hasLegacy {
		t.Fatalf("legacy blackwell_vfcount should be ignored, not retained in Extra: %+v", legacyBR.Extra)
	}
	if _, hasLegacyTG := legacyBR.Extra["type_group_seed"]; hasLegacyTG {
		t.Fatalf("legacy type_group_seed should be ignored, not retained in Extra: %+v", legacyBR.Extra)
	}
	if legacyBR.HasTypeTableRow("type-group-seed") || !legacyBR.HasTypeTableRow("type-table-accept") || !legacyBR.HasTypeTableRow("config-accept") {
		t.Fatalf("legacy type-group-seed row should be filtered out cleanly, got %v", legacyBR.TypeTableRows)
	}

	// 2. Manifest.
	var m Manifest
	m.Set("/etc/systemd/system/geforce-sriov-activate.service", "1111")
	m.Set("/usr/local/bin/geforce-sriov", "2222")
	rawM := FormatManifest(m)
	parsedM, err := ParseManifest(rawM)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if sum, ok := parsedM.Lookup("/usr/local/bin/geforce-sriov"); !ok || sum != "2222" {
		t.Fatalf("Manifest Lookup failed: %q, %v", sum, ok)
	}
	parsedM.Remove("/usr/local/bin/geforce-sriov")
	if _, ok := parsedM.Lookup("/usr/local/bin/geforce-sriov"); ok {
		t.Fatalf("Manifest Remove failed")
	}

	// 3. TypeTableRecord.
	tt := TypeTableRecord{
		DriverVersion: "620.70.04",
		SourceSHA256:  "src1",
		OutputSHA256:  "out1",
		TypeTableRows: []string{"type-table-accept", "config-accept"},
		CardMemoryGiB: map[devices.BDF]int{ada: 12, bw: 16},
		CardSubsystem: map[devices.BDF]uint16{ada: 0x100c, bw: 0x1010},
	}
	parsedTT, err := ParseTypeTableRecord(FormatTypeTableRecord(tt))
	if err != nil {
		t.Fatalf("ParseTypeTableRecord: %v", err)
	}
	if parsedTT.CardMemoryGiB[ada] != 12 || parsedTT.CardSubsystem[bw] != 0x1010 {
		t.Fatalf("TypeTableRecord round-trip mismatch: %+v", parsedTT)
	}

	// 4. PrepareAttempt (0.6.0 KV and legacy single-line).
	pa := ParsePrepareAttempt(FormatPrepareAttempt(PrepareAttempt{BootID: "boot-1", Reason: "remove-rescan:0000:03:00.0"}))
	if pa.BootID != "boot-1" || pa.Reason != "remove-rescan:0000:03:00.0" {
		t.Fatalf("PrepareAttempt round-trip mismatch: %+v", pa)
	}
	legacy := ParsePrepareAttempt([]byte("remove-rescan:0000:03:00.0\n"))
	if legacy.BootID != "" || legacy.Reason != "remove-rescan:0000:03:00.0" {
		t.Fatalf("legacy PrepareAttempt parse failed: %+v", legacy)
	}
}

func TestP2PConfigAndBuildRecordRoundTrip(t *testing.T) {
	// 1. D-DEFAULT-DC-WS defaults: workstation/DC features ON, gated/consumer features OFF.
	def := Default()
	if def.P2PMode() != P2POn || !def.P2PEnabled() {
		t.Fatalf("Default().P2PMode() = %q, want on (D-DEFAULT-DC-WS)", def.P2PMode())
	}
	if !def.ARI || !def.MSIX || def.VFBAR1 != VFBAR1Auto || !def.LiveMigration || !def.DCUnlocks || !def.TensorFP32 || !def.BlackwellMIG || def.OpenCScheduler {
		t.Fatalf("Default() DC/WS fields unexpected: %+v", def)
	}
	if def.HostDisplay != HostDisplayOff || def.HostCUDA {
		t.Fatalf("Default() consumer fields unexpected: %+v", def)
	}
	rawDef, err := FormatString(def)
	if err != nil {
		t.Fatalf("Format(Default): %v", err)
	}
	for _, wantLine := range []string{"p2p=on\n", "vf_bar1=auto\n", "live_migration=on\n", "dc_unlocks=on\n", "tensor_fp32=on\n", "mig=on\n", "openc_scheduler=off\n"} {
		if !strings.Contains(rawDef, wantLine) {
			t.Fatalf("Format(Default) missing %q:\n%s", wantLine, rawDef)
		}
	}

	// 1b. Toggling away from defaults explicitly emits the flipped values and survives Format -> Parse.
	optOut := Default()
	optOut.P2P = P2POff
	optOut.VFBAR1 = VFBAR1Off
	optOut.LiveMigration = false
	optOut.DCUnlocks = false
	optOut.TensorFP32 = false
	optOut.BlackwellMIG = false
	optOut.OpenCScheduler = true
	rawOptOut, err := Format(optOut)
	if err != nil {
		t.Fatalf("Format(optOut): %v", err)
	}
	assertHookCompatible(t, rawOptOut)
	for _, wantLine := range []string{"p2p=off\n", "vf_bar1=off\n", "live_migration=off\n", "dc_unlocks=off\n", "tensor_fp32=off\n", "mig=off\n", "openc_scheduler=on\n"} {
		if !strings.Contains(string(rawOptOut), wantLine) {
			t.Fatalf("Format(optOut) must explicitly emit %q:\n%s", wantLine, string(rawOptOut))
		}
	}
	parsedOptOut, err := Parse(rawOptOut)
	if err != nil {
		t.Fatalf("Parse(Format(optOut)): %v", err)
	}
	if parsedOptOut.Config.P2PMode() != P2POff || parsedOptOut.Config.P2PEnabled() ||
		parsedOptOut.Config.VFBAR1 != VFBAR1Off || parsedOptOut.Config.LiveMigration ||
		parsedOptOut.Config.DCUnlocks || parsedOptOut.Config.TensorFP32 || parsedOptOut.Config.BlackwellMIG || !parsedOptOut.Config.OpenCScheduler {
		t.Fatalf("opt-out round-trip failed: %+v", parsedOptOut.Config)
	}

	// 1c. Parsing an existing config file with no p2p/vf_bar1/live_migration/dc_unlocks/tensor_fp32/mig/openc_scheduler keys
	// inherits D-DEFAULT-DC-WS defaults cleanly (including openc_scheduler=off).
	legacyCfgRes, err := Parse([]byte("bdfs=0000:03:00.0\nvfs=4\n"))
	if err != nil {
		t.Fatalf("Parse(legacy): %v", err)
	}
	if legacyCfgRes.Config.P2PMode() != P2POn || legacyCfgRes.Config.VFBAR1 != VFBAR1Auto ||
		!legacyCfgRes.Config.LiveMigration || !legacyCfgRes.Config.DCUnlocks || !legacyCfgRes.Config.TensorFP32 ||
		legacyCfgRes.Config.OpenCScheduler || !legacyCfgRes.Config.BlackwellMIG {
		t.Fatalf("legacy config did not inherit D-DEFAULT-DC-WS defaults: %+v", legacyCfgRes.Config)
	}

	// 2. Parse p2p=on, p2p=cross, and p2p=off (with case normalization warning) and round-trip.
	for _, mode := range []string{P2POff, P2POn, P2PCross} {
		parsed, err := Parse([]byte("bdfs=0000:03:00.0,0000:04:00.0\np2p=" + strings.ToUpper(mode) + "\n"))
		if err != nil {
			t.Fatalf("Parse(p2p=%s): %v", mode, err)
		}
		if parsed.Config.P2P != mode || parsed.Config.P2PEnabled() != (mode != P2POff) {
			t.Fatalf("parsed P2P = %q, want %q", parsed.Config.P2P, mode)
		}
		if len(parsed.Warnings) == 0 {
			t.Fatalf("expected case-normalization warning for P2P=%s", strings.ToUpper(mode))
		}
		if err := parsed.Config.Validate(); err != nil {
			t.Fatalf("Validate(p2p=%s): %v", mode, err)
		}
		formatted, err := FormatString(parsed.Config)
		if err != nil {
			t.Fatalf("Format(p2p=%s): %v", mode, err)
		}
		if !strings.Contains(formatted, "p2p="+mode+"\n") {
			t.Fatalf("Format(p2p=%s) missing p2p=%s:\n%s", mode, mode, formatted)
		}
	}

	// 3. Invalid p2p values are rejected by both Parse and Validate.
	if _, err := Parse([]byte("p2p=invalid\n")); err == nil {
		t.Fatalf("expected Parse error for invalid p2p value")
	}
	bad := Default()
	bad.P2P = "invalid"
	if err := bad.Validate(); err == nil {
		t.Fatalf("expected Validate error for invalid p2p value")
	}

	// 4. BuildRecord round-trip for p2p=off|on|cross, Wave 2C bools, and legacy absent p2p -> "off".
	for _, mode := range []string{P2POff, P2POn, P2PCross} {
		br := BuildRecord{
			Kernel:         "7.0.14-16-pve",
			DriverVersion:  "620.70.04",
			VFCountCfg:     true,
			LiveMigration:  true,
			DCUnlocks:      true,
			BlackwellMIG:   true,
			HetShortfall:   true,
			OpenCScheduler: true,
			P2P:            mode,
		}
		raw := FormatBuildRecord(br)
		for _, wantLine := range []string{
			"p2p=" + mode + "\n",
			"vf_count_cfg=1\n",
			"live_migration=1\n",
			"dc_unlocks=1\n",
			"blackwell_mig=1\n",
			"het_shortfall=1\n",
			"openc_scheduler=1\n",
		} {
			if !strings.Contains(string(raw), wantLine) {
				t.Fatalf("FormatBuildRecord missing %q:\n%s", wantLine, string(raw))
			}
		}
		got, err := ParseBuildRecord(raw)
		if err != nil || got.P2P != mode || !got.VFCountCfg || !got.LiveMigration ||
			!got.DCUnlocks || !got.BlackwellMIG || !got.HetShortfall || !got.OpenCScheduler {
			t.Fatalf("ParseBuildRecord(p2p=%s) = (%+v, %v)", mode, got, err)
		}
	}
	legacyBR, err := ParseBuildRecord([]byte("kernel=7.0.14-16-pve\ndriver_version=620.70.04\nada_slot=1\n"))
	if err != nil || legacyBR.P2P != P2POff || legacyBR.VFCountCfg || legacyBR.LiveMigration ||
		legacyBR.DCUnlocks || legacyBR.BlackwellMIG || legacyBR.HetShortfall || legacyBR.OpenCScheduler {
		t.Fatalf("legacy BuildRecord without p2p/Wave2C keys should default to off/false, got (%+v, %v)", legacyBR, err)
	}
}

func TestNormalizeVFBAR1AndPerCardHelpers(t *testing.T) {
	goodCases := []struct {
		in      string
		wantStr string
		wantMiB uint64
	}{
		{"", VFBAR1Auto, 0},
		{"auto", VFBAR1Auto, 0},
		{" AUTO ", VFBAR1Auto, 0},
		{"off", VFBAR1Off, 0},
		{"OFF", VFBAR1Off, 0},
		{"64m", "64m", 64},
		{"64", "64m", 64},
		{"128M", "128m", 128},
		{"128", "128m", 128},
		{"256m", "256m", 256},
		{"256", "256m", 256},
		{"512m", "512m", 512},
		{"512", "512m", 512},
		{"1024", "1g", 1024},
		{"1024m", "1g", 1024},
		{"1g", "1g", 1024},
		{"1G", "1g", 1024},
		{"2g", "2g", 2048},
		{"2048", "2g", 2048},
		{"4g", "4g", 4096},
		{"4096", "4g", 4096},
		{"8g", "8g", 8192},
		{"8192", "8g", 8192},
		{"16g", "16g", 16384},
		{"16384", "16g", 16384},
		{"32g", "32g", 32768},
		{"32768", "32g", 32768},
		{"32768m", "32g", 32768},
	}
	for _, tc := range goodCases {
		gotStr, gotMiB, err := NormalizeVFBAR1(tc.in)
		if err != nil || gotStr != tc.wantStr || gotMiB != tc.wantMiB {
			t.Errorf("NormalizeVFBAR1(%q) = (%q, %d, %v), want (%q, %d, nil)", tc.in, gotStr, gotMiB, err, tc.wantStr, tc.wantMiB)
		}
	}

	badCases := []string{
		"0", "32", "32m", "64g", "65536", "3g", "6g", "12g", "24g",
		"100", "192m", "300m", "-4g", "1.5g", "064m", "m", "g", "on", "bogus",
	}
	for _, bad := range badCases {
		if s, m, err := NormalizeVFBAR1(bad); err == nil {
			t.Errorf("NormalizeVFBAR1(%q) unexpectedly succeeded: (%q, %d)", bad, s, m)
		}
	}

	ada, _ := devices.ParsePF("0000:03:00.0")
	bw, _ := devices.ParsePF("0000:04:00.0")
	unselected, _ := devices.ParsePF("0000:05:00.0")

	// Parse global + per-card vf_bar1 with normalization and unselected warning.
	res, err := Parse([]byte(strings.Join([]string{
		"bdfs=0000:03:00.0,0000:04:00.0",
		"vf_bar1=OFF",
		"vf_bar1.04:00.0=4096",
		"vf_bar1.05:00.0=2g",
	}, "\n") + "\n"))
	if err != nil {
		t.Fatalf("Parse vf_bar1: %v", err)
	}
	if res.Config.VFBAR1For(ada) != VFBAR1Off || res.Config.VFBAR1Enabled(ada) {
		t.Fatalf("ada VFBAR1 = %q enabled=%v, want off/false", res.Config.VFBAR1For(ada), res.Config.VFBAR1Enabled(ada))
	}
	if res.Config.VFBAR1For(bw) != "4g" || !res.Config.VFBAR1Enabled(bw) {
		t.Fatalf("bw VFBAR1 = %q enabled=%v, want 4g/true", res.Config.VFBAR1For(bw), res.Config.VFBAR1Enabled(bw))
	}
	if res.Config.VFBAR1For(unselected) != "2g" {
		t.Fatalf("unselected VFBAR1 = %q, want 2g", res.Config.VFBAR1For(unselected))
	}
	if !res.Config.HasAnyVFParams() {
		t.Fatalf("HasAnyVFParams should be true when bw has vf_bar1=4g")
	}
	joinedWarns := strings.Join(res.Warnings, "\n")
	if !strings.Contains(joinedWarns, "vf_bar1.0000:05:00.0") {
		t.Fatalf("expected unselected card warning for vf_bar1.0000:05:00.0, got:\n%s", joinedWarns)
	}

	// HasAnyVFParams remains true for selected cards because linux_interrupt_optimization=1 is emitted by default.
	offCfg := Default()
	offCfg.BDFs = []devices.BDF{ada, bw}
	offCfg.VFBAR1 = VFBAR1Off
	if !offCfg.HasAnyVFParams() {
		t.Fatalf("HasAnyVFParams should be true for selected cards (linux_interrupt_optimization=1)")
	}
	offCfg.FRLPerCard[ada] = FRLOff
	if !offCfg.HasAnyVFParams() {
		t.Fatalf("HasAnyVFParams should be true when frame_rate_cap=off even with vf_bar1=off")
	}
	emptyCfg := Default()
	if emptyCfg.HasAnyVFParams() {
		t.Fatalf("HasAnyVFParams should be false with no selected BDFs")
	}

	// Validate rejects bad VFBAR1 and VFBAR1PerCard values.
	badGlobal := Default()
	badGlobal.VFBAR1 = "3g"
	if err := badGlobal.Validate(); err == nil {
		t.Fatalf("Validate should reject non-pow2 global VFBAR1")
	}
	badPerCard := Default()
	badPerCard.BDFs = []devices.BDF{ada}
	badPerCard.VFBAR1PerCard[ada] = "64g"
	if err := badPerCard.Validate(); err == nil {
		t.Fatalf("Validate should reject out-of-range per-card VFBAR1")
	}
}

func TestGap4MixedSizeHardRefusals(t *testing.T) {
	ada, _ := devices.ParsePF("0000:03:00.0")
	bw, _ := devices.ParsePF("0000:04:00.0")

	// 1. Host CUDA conflict (HARD REFUSE).
	cCUDA := Default()
	cCUDA.BDFs = []devices.BDF{ada}
	cCUDA.VFsPerCard[ada] = 3
	cCUDA.VFTypesPerCard[ada] = []int{945, 944, 942}
	cCUDA.HostCUDA = true
	if err := cCUDA.Validate(); err == nil || !strings.Contains(err.Error(), "CHID 0") || !strings.Contains(err.Error(), "0x51") ||
		!strings.Contains(err.Error(), "--host-cuda off") || !strings.Contains(err.Error(), "--vf-types 0000:03:00.0=default") {
		t.Fatalf("expected CHID-0 0x51 error with actionable flags for host_cuda+vf_types, got: %v", err)
	}

	// 2. Host display conflict on single selected GPU (Validate refuses).
	for _, hd := range []HostDisplayMode{HostDisplayConsole, HostDisplayDesktop} {
		cDisp := Default()
		cDisp.BDFs = []devices.BDF{ada}
		cDisp.VFsPerCard[ada] = 2
		cDisp.VFTypesPerCard[ada] = []int{945, 944}
		cDisp.HostDisplay = hd
		if err := cDisp.Validate(); err == nil || !strings.Contains(err.Error(), "0x51") ||
			!strings.Contains(err.Error(), "--host-display off") || !strings.Contains(err.Error(), "--vf-types 0000:03:00.0=default") {
			t.Fatalf("Validate(1-GPU host_display=%s + vf_types) = %v, want 0x51 error with actionable flags", hd, err)
		}
		// ValidateForHost refuses when bootBDFs[ada]=true, allows when boot GPU is elsewhere.
		if err := cDisp.ValidateForHost(map[devices.BDF]bool{ada: true}); err == nil || !strings.Contains(err.Error(), "0x51") {
			t.Fatalf("ValidateForHost(boot=ada, host_display=%s + vf_types) = %v, want 0x51 error", hd, err)
		}
		if err := cDisp.ValidateForHost(map[devices.BDF]bool{bw: true}); err != nil {
			t.Fatalf("ValidateForHost(boot=other, host_display=%s + vf_types) should pass, got: %v", hd, err)
		}
	}

	// 2b. Multi-GPU host: boot display on GPU A + mixed-size vf_types on VM-only GPU B is ALLOWED;
	// mixed-size vf_types on boot GPU A is REFUSED by ValidateForHost.
	cMulti := Default()
	cMulti.BDFs = []devices.BDF{ada, bw}
	cMulti.VFsPerCard[bw] = 2
	cMulti.VFTypesPerCard[bw] = []int{1525, 1521}
	cMulti.HostDisplay = HostDisplayDesktop
	if err := cMulti.Validate(); err != nil {
		t.Fatalf("Validate(2-GPU host_display=desktop + vf_types on bw) should pass, got: %v", err)
	}
	if err := cMulti.ValidateForHost(map[devices.BDF]bool{ada: true}); err != nil {
		t.Fatalf("ValidateForHost(boot=ada, vf_types on bw) should pass, got: %v", err)
	}
	if err := cMulti.ValidateForHost(map[devices.BDF]bool{bw: true}); err == nil || !strings.Contains(err.Error(), "0x51") {
		t.Fatalf("ValidateForHost(boot=bw, vf_types on bw) = %v, want 0x51 error", err)
	}

	// 3. Fixed-share scheduler conflict (global and per-card).
	cFixed := Default()
	cFixed.BDFs = []devices.BDF{ada}
	cFixed.VFsPerCard[ada] = 2
	cFixed.VFTypesPerCard[ada] = []int{945, 944}
	cFixed.Scheduler = SchedFixedShare
	if err := cFixed.Validate(); err == nil || !strings.Contains(err.Error(), "fixed-share") ||
		!strings.Contains(err.Error(), "--scheduler 0000:03:00.0=best-effort") || !strings.Contains(err.Error(), "--vf-types 0000:03:00.0=default") {
		t.Fatalf("expected fixed-share refusal with actionable flags, got: %v", err)
	}
	cFixedPerCard := Default()
	cFixedPerCard.BDFs = []devices.BDF{ada}
	cFixedPerCard.VFsPerCard[ada] = 2
	cFixedPerCard.VFTypesPerCard[ada] = []int{945, 944}
	cFixedPerCard.SchedulerPerCard[ada] = SchedFixedShare
	if err := cFixedPerCard.Validate(); err == nil || !strings.Contains(err.Error(), "fixed-share") {
		t.Fatalf("expected per-card fixed-share refusal, got: %v", err)
	}
	// Equal-share + mixed-size IS allowed.
	cFixedPerCard.SchedulerPerCard[ada] = SchedEqualShare
	if err := cFixedPerCard.Validate(); err != nil {
		t.Fatalf("equal-share + vf_types should pass, got: %v", err)
	}

	// 4. len(vf_types) > VFsFor(bdf) conflict.
	cCount := Default()
	cCount.BDFs = []devices.BDF{ada}
	cCount.VFsPerCard[ada] = 2
	cCount.VFTypesPerCard[ada] = []int{945, 944, 942}
	if err := cCount.Validate(); err == nil || !strings.Contains(err.Error(), "exceeding vfs") {
		t.Fatalf("expected vf_types count > vfs refusal, got: %v", err)
	}
}

func TestConfigExampleMatchesDefaultsAndHookFormat(t *testing.T) {
	p := filepath.Join("..", "..", "config", "config.example")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	assertHookCompatible(t, raw)
	res, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse(%s): %v", p, err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("%s produced warnings: %v", p, res.Warnings)
	}
	if err := res.Config.Validate(); err != nil {
		t.Fatalf("Validate(%s): %v", p, err)
	}
	if res.Config.P2PMode() != P2POn || res.Config.VFBAR1 != VFBAR1Auto ||
		!res.Config.LiveMigration || !res.Config.DCUnlocks || !res.Config.TensorFP32 ||
		res.Config.OpenCScheduler || !res.Config.BlackwellMIG ||
		res.Config.HostDisplay != HostDisplayOff || res.Config.HostCUDA {
		t.Fatalf("%s did not match D-DEFAULT-DC-WS defaults: %+v", p, res.Config)
	}
}

func TestConfigVFParamsFormattingAndExplicitVFTypes(t *testing.T) {
	ada, _ := devices.ParsePF("0000:03:00.0")
	bw, _ := devices.ParsePF("0000:04:00.0")

	cfg := Default()
	cfg.BDFs = []devices.BDF{ada, bw}
	cfg.VFBAR1 = VFBAR1Auto
	cfg.FRLPerCard[bw] = FRLOff

	if cfg.HasAnyExplicitVFTypes() {
		t.Fatalf("expected HasAnyExplicitVFTypes=false on default type=auto config")
	}
	wantDefault := "0000:03:00.0=linux_interrupt_optimization=1,override_bar1_size=1;0000:04:00.0=frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1"
	if got := cfg.FormatDefaultVGPUParams(); got != wantDefault {
		t.Fatalf("FormatDefaultVGPUParams() = %q, want %q", got, wantDefault)
	}

	cfg.VFBAR1PerCard[ada] = VFBAR1Off
	wantBWOnly := "0000:03:00.0=linux_interrupt_optimization=1;0000:04:00.0=frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1"
	if got := cfg.FormatDefaultVGPUParams(); got != wantBWOnly {
		t.Fatalf("FormatDefaultVGPUParams(ada vf_bar1=off) = %q, want %q", got, wantBWOnly)
	}

	cfg.VFBAR1 = VFBAR1Off
	cfg.FRLPerCard = map[devices.BDF]FRLMode{}
	wantIntOptOnly := "0000:03:00.0=linux_interrupt_optimization=1;0000:04:00.0=linux_interrupt_optimization=1"
	if got := cfg.FormatDefaultVGPUParams(); got != wantIntOptOnly {
		t.Fatalf("FormatDefaultVGPUParams(vf_bar1=off, frl=default) = %q, want %q", got, wantIntOptOnly)
	}
	cfgEmpty := cfg
	cfgEmpty.BDFs = nil
	if got := cfgEmpty.FormatDefaultVGPUParams(); got != "" {
		t.Fatalf("FormatDefaultVGPUParams(no BDFs) = %q, want empty", got)
	}

	cfg.TypePerCard[ada] = 943
	if !cfg.HasAnyExplicitVFTypes() {
		t.Fatalf("expected HasAnyExplicitVFTypes=true when TypePerCard set")
	}
	delete(cfg.TypePerCard, ada)
	cfg.VFTypesPerCard[bw] = []int{1525, 1519}
	if !cfg.HasAnyExplicitVFTypes() {
		t.Fatalf("expected HasAnyExplicitVFTypes=true when VFTypesPerCard set")
	}
}
