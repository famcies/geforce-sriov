package driver

import (
	"bytes"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	geforcesriov "github.com/noon-at-cgn/geforce-sriov"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

var hunkHeaderRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@`)

type pendingPatchEdit struct {
	targetPath string
	data       []byte
	mode       fs.FileMode
}

type patchHunk struct {
	start       int
	end         int
	replacement [][]byte
	header      string
}

// SourcePatchReader reads a named embedded source patch (for example
// "gpu-allow.patch" or "client-accept.patch"). When nil, embedded files from
// geforcesriov.DriverPatches are read.
type SourcePatchReader func(name string) ([]byte, error)

func defaultSourcePatchReader(name string) ([]byte, error) {
	patchPath := "driver-patches/" + strings.TrimPrefix(name, "driver-patches/")
	return geforcesriov.DriverPatches.ReadFile(patchPath)
}

// ComputeSourcePatchesHash returns a deterministic SHA-256 hex digest covering
// all embedded source patches applicable to the build (gpu-allow.patch when
// KeepBootDisplay is set; client-accept.patch and linuxGuestVer when
// KeepBootDisplay or HostCUDA is set and linuxGuestVer differs from driverVer;
// cprm-nostall-nvc.patch when OpenCScheduler is set;
// hags-gb20x-gfxp-wfi.patch for nvidia.ko nv.c;
// os-free-mem-vmalloc-guard.patch for nvidia.ko os-interface.c;
// the version-safe is_virtfn PM/shutdown guard for nvidia.ko nv.c and nv-pci.c;
// and vgpu-vfio-default-params.patch + vgpu-vfio-mig-state.patch for
// nvidia-vgpu-vfio.ko).
func ComputeSourcePatchesHash(cfg config.Config, driverVer, linuxGuestVer string, reader SourcePatchReader) string {
	return computeSourcePatchesHashFor(cfg.KeepBootDisplay(),
		(cfg.KeepBootDisplay() || cfg.HostCUDA) && linuxGuestVer != "" && linuxGuestVer != driverVer,
		cfg.OpenCScheduler,
		true,
		true,
		true,
		linuxGuestVer, reader)
}

func computeSourcePatchesHashFor(wantGPUAllow, wantClientAccept, wantOpenCSched, wantHagsGFXPWFI, wantOSFreeMemGuard, wantVGPUVFIOParams bool, linuxGuestVer string, reader SourcePatchReader) string {
	if reader == nil {
		reader = defaultSourcePatchReader
	}
	var parts []string
	if wantGPUAllow {
		if raw, err := reader("gpu-allow.patch"); err == nil {
			parts = append(parts, "gpu-allow.patch="+sha256Hex(raw))
		}
	}
	if wantClientAccept && linuxGuestVer != "" {
		if raw, err := reader("client-accept.patch"); err == nil {
			parts = append(parts, "client-accept.patch:"+linuxGuestVer+"="+sha256Hex(raw))
		}
	}
	if wantOpenCSched {
		if raw, err := reader("cprm-nostall-nvc.patch"); err == nil {
			parts = append(parts, "cprm-nostall-nvc.patch="+sha256Hex(raw))
		}
	}
	if wantHagsGFXPWFI {
		if raw, err := reader("hags-gb20x-gfxp-wfi.patch"); err == nil {
			parts = append(parts, "hags-gb20x-gfxp-wfi.patch="+sha256Hex(raw))
		}
	}
	if wantOSFreeMemGuard {
		if raw, err := reader("os-free-mem-vmalloc-guard.patch"); err == nil {
			parts = append(parts, "os-free-mem-vmalloc-guard.patch="+sha256Hex(raw))
		}
		parts = append(parts, "virtfn-pm-shutdown-guard="+virtfnPMShutdownGuardDigest())
	}
	if wantVGPUVFIOParams {
		if raw, err := reader("vgpu-vfio-default-params.patch"); err == nil {
			parts = append(parts, "vgpu-vfio-default-params.patch="+sha256Hex(raw))
		}
		if raw, err := reader("vgpu-vfio-mig-state.patch"); err == nil {
			parts = append(parts, "vgpu-vfio-mig-state.patch="+sha256Hex(raw))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return sha256Hex([]byte(strings.Join(parts, "\n") + "\n"))
}

// CombinePatchsetHash folds binaryHash (from ELF PatchObject) and sourceHash
// (from ComputeSourcePatchesHash) into the BuildRecord patchset_sha256 digest.
func CombinePatchsetHash(binaryHash, sourceHash string) string {
	if sourceHash == "" {
		return binaryHash
	}
	return sha256Hex([]byte("binary=" + binaryHash + "\nsource=" + sourceHash + "\n"))
}

// ApplyEmbeddedPatch reads driver-patches/<patchName> from the embedded FS
// (geforcesriov.DriverPatches) and applies it cleanly to treeDir.
func ApplyEmbeddedPatch(h sys.Host, treeDir, patchName string, replacements map[string]string) error {
	patchPath := "driver-patches/" + strings.TrimPrefix(patchName, "driver-patches/")
	raw, err := geforcesriov.DriverPatches.ReadFile(patchPath)
	if err != nil {
		return fmt.Errorf("read embedded patch %s: %w", patchPath, err)
	}
	return ApplySourcePatch(h, treeDir, raw, replacements)
}

// ApplySourcePatch applies an exact, unique unified-diff patch to regular files
// inside treeDir. Every hunk must match exactly once (zero fuzzy offsets). All
// files and hunks are validated before any file is written.
func ApplySourcePatch(h sys.Host, treeDir string, patchData []byte, replacements map[string]string) error {
	if len(replacements) > 0 {
		text := string(patchData)
		for k, v := range replacements {
			text = strings.ReplaceAll(text, k, v)
		}
		patchData = []byte(text)
	}

	lines := splitKeepEnds(patchData)
	i := 0
	for i < len(lines) && !bytes.HasPrefix(lines[i], []byte("--- ")) {
		i++
	}

	seen := make(map[string]bool)
	var edits []pendingPatchEdit

	for i < len(lines) {
		if !bytes.HasPrefix(lines[i], []byte("--- a/")) || i+1 >= len(lines) || !bytes.HasPrefix(lines[i+1], []byte("+++ b/")) {
			return fmt.Errorf("source patch: invalid file header at line %d", i+1)
		}
		relName := strings.TrimSpace(string(lines[i][6:]))
		bName := strings.TrimSpace(string(lines[i+1][6:]))
		if relName == "" || relName != bName || !safeRelPath(relName) {
			return fmt.Errorf("source patch: invalid target path %q", relName)
		}
		if seen[relName] {
			return fmt.Errorf("source patch: duplicate file target %q", relName)
		}
		seen[relName] = true

		// Ensure no symlink traversal along target path components.
		parts := strings.Split(relName, "/")
		cur := treeDir
		for _, part := range parts {
			cur = filepath.Join(cur, part)
			lfi, err := h.Lstat(cur)
			if err != nil {
				return fmt.Errorf("source patch: %s: %w", relName, err)
			}
			if lfi.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("source patch: %s: refusing symlink target", relName)
			}
		}

		targetPath := filepath.Join(treeDir, filepath.FromSlash(relName))
		fi, err := h.Stat(targetPath)
		if err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("source patch: %s: missing or not a regular file", relName)
		}
		origBytes, err := h.ReadFile(targetPath)
		if err != nil {
			return fmt.Errorf("source patch: read %s: %w", relName, err)
		}
		origLines := splitKeepEnds(origBytes)

		i += 2
		var hunks []patchHunk
		for i < len(lines) && bytes.HasPrefix(lines[i], []byte("@@ ")) {
			hdr := strings.TrimSpace(string(lines[i]))
			if !hunkHeaderRe.MatchString(hdr) {
				return fmt.Errorf("source patch: %s: invalid hunk header %q", relName, hdr)
			}
			i++
			var before, after [][]byte
			for i < len(lines) {
				line := lines[i]
				if bytes.HasPrefix(line, []byte("--- ")) || bytes.HasPrefix(line, []byte("+++ ")) || bytes.HasPrefix(line, []byte("@@ ")) {
					break
				}
				if len(line) == 0 {
					break
				}
				tag := line[0]
				if tag != ' ' && tag != '+' && tag != '-' {
					break
				}
				val := line[1:]
				if tag != '+' {
					before = append(before, val)
				}
				if tag != '-' {
					after = append(after, val)
				}
				i++
			}
			if len(before) == 0 {
				return fmt.Errorf("source patch: %s: empty context in hunk %s", relName, hdr)
			}
			locs := findLineMatches(origLines, before)
			if len(locs) != 1 {
				return fmt.Errorf("source patch: %s: hunk %s: expected 1 exact match, found %d", relName, hdr, len(locs))
			}
			pos := locs[0]
			hunks = append(hunks, patchHunk{
				start:       pos,
				end:         pos + len(before),
				replacement: after,
				header:      hdr,
			})
		}
		if len(hunks) == 0 {
			return fmt.Errorf("source patch: %s: no hunks", relName)
		}

		sort.Slice(hunks, func(a, b int) bool { return hunks[a].start < hunks[b].start })
		for j := 0; j+1 < len(hunks); j++ {
			if hunks[j].end > hunks[j+1].start {
				return fmt.Errorf("source patch: %s: overlapping hunks %s and %s", relName, hunks[j].header, hunks[j+1].header)
			}
		}

		// Reconstruct patched file from back to front so earlier indices stay valid.
		outLines := append([][]byte(nil), origLines...)
		for j := len(hunks) - 1; j >= 0; j-- {
			hk := hunks[j]
			next := make([][]byte, 0, len(outLines)-(hk.end-hk.start)+len(hk.replacement))
			next = append(next, outLines[:hk.start]...)
			next = append(next, hk.replacement...)
			next = append(next, outLines[hk.end:]...)
			outLines = next
		}

		var buf bytes.Buffer
		for _, l := range outLines {
			buf.Write(l)
		}
		edits = append(edits, pendingPatchEdit{
			targetPath: targetPath,
			data:       buf.Bytes(),
			mode:       fi.Mode().Perm(),
		})

		for i < len(lines) && !bytes.HasPrefix(lines[i], []byte("--- ")) {
			i++
		}
	}

	if len(edits) == 0 {
		return fmt.Errorf("source patch: no file headers found")
	}

	for _, e := range edits {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := h.AtomicWriteFile(e.targetPath, e.data, mode); err != nil {
			return fmt.Errorf("source patch: write %s: %w", e.targetPath, err)
		}
	}
	return nil
}

func splitKeepEnds(data []byte) [][]byte {
	if len(data) == 0 {
		return nil
	}
	var out [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			out = append(out, data[start:i+1])
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, data[start:])
	}
	return out
}

func safeRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func findLineMatches(haystack, needle [][]byte) []int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return nil
	}
	var matches []int
	limit := len(haystack) - len(needle)
	for i := 0; i <= limit; i++ {
		ok := true
		for j := 0; j < len(needle); j++ {
			if !bytes.Equal(haystack[i+j], needle[j]) {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, i)
		}
	}
	return matches
}

type virtfnGuardAnchor struct {
	name  string
	re    *regexp.Regexp
	guard string
}

type virtfnGuardFile struct {
	relPath string
	anchors []virtfnGuardAnchor
}

var virtfnPMShutdownGuardFiles = []virtfnGuardFile{
	{
		relPath: "nvidia/nv.c",
		anchors: []virtfnGuardAnchor{
			{
				name: "nv_pmops_runtime_suspend",
				re:   regexp.MustCompile(`(?m)^(?:static[ \t]+)?int\s+nv_pmops_runtime_suspend\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n" +
					"        return -EBUSY;\n" +
					"#endif\n",
			},
			{
				name: "nv_pmops_runtime_resume",
				re:   regexp.MustCompile(`(?m)^(?:static[ \t]+)?int\s+nv_pmops_runtime_resume\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n" +
					"        return 0;\n" +
					"#endif\n",
			},
			{
				name: "nvidia_suspend",
				re:   regexp.MustCompile(`(?m)^(?:static\s+)?NV_STATUS\s+nvidia_suspend\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n" +
					"        return NV_OK;\n" +
					"#endif\n",
			},
			{
				name: "nvidia_resume",
				re:   regexp.MustCompile(`(?m)^(?:static\s+)?NV_STATUS\s+nvidia_resume\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n" +
					"        return NV_OK;\n" +
					"#endif\n",
			},
		},
	},
	{
		relPath: "nvidia/nv-pci.c",
		anchors: []virtfnGuardAnchor{
			{
				name: "nv_pci_shutdown",
				re:   regexp.MustCompile(`(?m)^(?:static\s+)?void\s+nv_pci_shutdown\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (pci_dev->is_virtfn)\n" +
					"        return;\n" +
					"#endif\n",
			},
		},
	},
}

func virtfnPMShutdownGuardDigest() string {
	var b strings.Builder
	b.WriteString("virtfn-pm-shutdown-guard-v2\n")
	for _, f := range virtfnPMShutdownGuardFiles {
		b.WriteString(f.relPath)
		b.WriteByte('\n')
		for _, a := range f.anchors {
			b.WriteString(a.name)
			b.WriteByte('=')
			b.WriteString(a.guard)
		}
	}
	return sha256Hex([]byte(b.String()))
}

var cDeclKeywordPrefixes = []string{
	"struct ", "union ", "enum ",
	"const ", "volatile ", "static ", "register ",
	"unsigned ", "signed ", "long ", "short ",
	"int ", "char ", "void ", "bool ",
	"size_t ", "ssize_t ",
}

var cStmtKeywords = map[string]bool{
	"if": true, "else": true, "for": true, "while": true, "do": true,
	"switch": true, "case": true, "default": true,
	"return": true, "goto": true, "break": true, "continue": true,
}

func isCIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

// isCDeclarationLine reports whether trimmed is a single-line C local variable
// declaration (as opposed to an executable statement).
func isCDeclarationLine(trimmed string) bool {
	if !strings.HasSuffix(trimmed, ";") {
		return false
	}
	lhs := strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
	if eq := strings.IndexByte(lhs, '='); eq >= 0 {
		lhs = strings.TrimSpace(lhs[:eq])
	}
	if lhs == "" {
		return false
	}
	for _, pfx := range cDeclKeywordPrefixes {
		if strings.HasPrefix(lhs, pfx) {
			return true
		}
	}
	// Function-pointer declaration such as `NvU32 (*cb)(struct device *dev);`.
	if strings.Contains(lhs, "(*") {
		return true
	}
	// Any remaining '(' is a function call or control-flow statement, not a decl.
	if strings.ContainsAny(lhs, "()") {
		return false
	}
	// Typedef declaration such as `NV_STATUS status` or `nv_linux_state_t *nvl`.
	// Split on whitespace and '*' while rejecting C statement keywords.
	fields := strings.Fields(strings.ReplaceAll(lhs, "*", " "))
	if len(fields) < 2 {
		return false
	}
	if cStmtKeywords[fields[0]] {
		return false
	}
	return isCIdent(fields[0]) && isCIdent(strings.TrimRight(fields[1], ",[]0123456789"))
}

// findC90DeclBlockEnd scans forward from bodyStart (immediately after the
// function's opening "{\n") and returns the byte offset immediately after the
// leading local variable declarations (including balanced #if/#endif blocks
// that declare locals). Placing statements at this offset satisfies C90
// (-Wdeclaration-after-statement) while remaining idempotent on re-application.
func findC90DeclBlockEnd(src []byte, bodyStart int) int {
	pos := bodyStart
	insertPos := bodyStart
	ifDepth := 0
	blockHasDecl := false
	blockHasStmt := false

	for pos < len(src) {
		nl := bytes.IndexByte(src[pos:], '\n')
		var lineEnd int
		if nl < 0 {
			lineEnd = len(src)
		} else {
			lineEnd = pos + nl + 1
		}
		trimmed := strings.TrimSpace(string(src[pos:lineEnd]))
		pos = lineEnd

		if trimmed == "" || strings.HasPrefix(trimmed, "//") ||
			(strings.HasPrefix(trimmed, "/*") && strings.HasSuffix(trimmed, "*/")) {
			continue
		}
		if strings.HasPrefix(trimmed, "#if") {
			if ifDepth == 0 {
				blockHasDecl = false
				blockHasStmt = false
			}
			ifDepth++
			continue
		}
		if strings.HasPrefix(trimmed, "#else") || strings.HasPrefix(trimmed, "#elif") {
			continue
		}
		if strings.HasPrefix(trimmed, "#endif") {
			if ifDepth > 0 {
				ifDepth--
				if ifDepth == 0 {
					if blockHasDecl {
						insertPos = lineEnd
						if blockHasStmt {
							break
						}
					} else if blockHasStmt {
						break
					}
				}
			}
			continue
		}
		if isCDeclarationLine(trimmed) {
			if ifDepth == 0 {
				insertPos = lineEnd
			} else {
				blockHasDecl = true
			}
			continue
		}
		if ifDepth == 0 {
			break
		}
		blockHasStmt = true
	}

	return insertPos
}

// ApplyVirtfnPMShutdownGuard inserts early is_virtfn guards at the top of the
// runtime PM, system PM, and PCI shutdown handlers in nvidia/nv.c and
// nvidia/nv-pci.c. SR-IOV VFs bound to nvidia.ko carry NULL pci_get_drvdata();
// without these guards, runtime suspend/resume (including CONFIG_PM_DEVFREQ),
// system suspend/resume, or PCI shutdown dereference NULL nvl/nv pointers.
//
// Matching only each function signature through its opening brace makes the
// guard version-safe across both R580 and R620 (proprietary and open) source
// trees, idempotent on re-application, and fail-closed if any anchor is missing
// or ambiguous. All files and anchors are validated before any file is written.
func ApplyVirtfnPMShutdownGuard(h sys.Host, treeDir string) error {
	type insertion struct {
		pos   int
		guard []byte
	}
	var edits []pendingPatchEdit

	for _, spec := range virtfnPMShutdownGuardFiles {
		relName := spec.relPath
		if !safeRelPath(relName) {
			return fmt.Errorf("virtfn PM/shutdown guard: invalid target path %q", relName)
		}
		parts := strings.Split(relName, "/")
		cur := treeDir
		for _, part := range parts {
			cur = filepath.Join(cur, part)
			lfi, err := h.Lstat(cur)
			if err != nil {
				return fmt.Errorf("virtfn PM/shutdown guard: %s: %w", relName, err)
			}
			if lfi.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("virtfn PM/shutdown guard: %s: refusing symlink target", relName)
			}
		}

		targetPath := filepath.Join(treeDir, filepath.FromSlash(relName))
		fi, err := h.Stat(targetPath)
		if err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("virtfn PM/shutdown guard: %s: missing or not a regular file", relName)
		}
		origBytes, err := h.ReadFile(targetPath)
		if err != nil {
			return fmt.Errorf("virtfn PM/shutdown guard: read %s: %w", relName, err)
		}

		var ins []insertion
		for _, anchor := range spec.anchors {
			locs := anchor.re.FindAllIndex(origBytes, -1)
			if len(locs) != 1 {
				return fmt.Errorf("virtfn PM/shutdown guard: %s: anchor %s: expected 1 match, found %d",
					relName, anchor.name, len(locs))
			}
			insertPos := findC90DeclBlockEnd(origBytes, locs[0][1])
			guardBytes := []byte(anchor.guard)
			if bytes.HasPrefix(origBytes[insertPos:], guardBytes) {
				continue
			}
			// Also detect an existing guard preceded only by a blank line.
			trimmedRest := bytes.TrimLeft(origBytes[insertPos:], " \t\r\n")
			if bytes.HasPrefix(trimmedRest, guardBytes) {
				continue
			}
			ins = append(ins, insertion{pos: insertPos, guard: guardBytes})
		}

		if len(ins) == 0 {
			continue
		}

		sort.Slice(ins, func(a, b int) bool { return ins[a].pos < ins[b].pos })
		out := append([]byte(nil), origBytes...)
		for j := len(ins) - 1; j >= 0; j-- {
			p := ins[j].pos
			g := ins[j].guard
			next := make([]byte, 0, len(out)+len(g))
			next = append(next, out[:p]...)
			next = append(next, g...)
			next = append(next, out[p:]...)
			out = next
		}

		edits = append(edits, pendingPatchEdit{
			targetPath: targetPath,
			data:       out,
			mode:       fi.Mode().Perm(),
		})
	}

	for _, e := range edits {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := h.AtomicWriteFile(e.targetPath, e.data, mode); err != nil {
			return fmt.Errorf("virtfn PM/shutdown guard: write %s: %w", e.targetPath, err)
		}
	}
	return nil
}
