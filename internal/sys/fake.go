package sys

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ExecCall records a single subprocess invocation made against FakeHost.
type ExecCall struct {
	Name string
	Args []string
	Env  []string
	Dir  string
}

// FakeHost is a fast, purely in-memory Host double for unit tests.
type FakeHost struct {
	mu sync.Mutex

	Files    map[string][]byte
	Dirs     map[string]fs.FileMode
	Symlinks map[string]string
	Modes    map[string]fs.FileMode

	ExecHandler    func(name string, args []string) (ExecResult, error)
	ExecEnvHandler func(env []string, dir string, name string, args []string) (ExecResult, error)
	WriteHook      func(resolvedPath string, data []byte) error
	Calls          []ExecCall
	LookPaths      map[string]string

	UID          int
	HostName     string
	Kernel       string
	Boot         string
	ProcCmdline  string
	Env          map[string]string
	UnitsActive  map[string]bool
	UnitsEnabled map[string]bool
	TTY          bool

	Clock         time.Time
	SleepDuration time.Duration
	NotifyStates  []string

	SysfsRoot string
	ProcRoot  string
	RootDir   string

	Locks map[string]bool
}

var _ Host = (*FakeHost)(nil)

// NewFakeHost returns a ready-to-use FakeHost with initialized maps and sane defaults.
func NewFakeHost() *FakeHost {
	return &FakeHost{
		Files:        make(map[string][]byte),
		Dirs:         map[string]fs.FileMode{"/": 0o755},
		Symlinks:     make(map[string]string),
		Modes:        make(map[string]fs.FileMode),
		LookPaths:    make(map[string]string),
		HostName:     "fakehost",
		Kernel:       "6.8.12-test",
		Boot:         "00000000-0000-0000-0000-000000000001",
		Env:          make(map[string]string),
		UnitsActive:  make(map[string]bool),
		UnitsEnabled: make(map[string]bool),
		Clock:        time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		SysfsRoot:    "/sys",
		ProcRoot:     "/proc",
		RootDir:      "/",
		Locks:        make(map[string]bool),
	}
}

func cleanFakePath(p string) string {
	if p == "" {
		return "/"
	}
	return path.Clean(p)
}

// AddFile is a test convenience helper that writes a string file with mode 0644.
func (f *FakeHost) AddFile(p, content string) {
	f.AddFileBytes(p, []byte(content), 0o644)
}

// AddFileBytes stores a copy of data at p with mode perm.
func (f *FakeHost) AddFileBytes(p string, data []byte, perm fs.FileMode) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p = cleanFakePath(p)
	delete(f.Symlinks, p)
	cp := append([]byte(nil), data...)
	f.Files[p] = cp
	f.Modes[p] = perm
	f.ensureParentsLocked(p)
}

// AddSymlink records a symbolic link at link pointing to target.
func (f *FakeHost) AddSymlink(link, target string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	link = cleanFakePath(link)
	delete(f.Files, link)
	f.Symlinks[link] = target
	f.ensureParentsLocked(link)
}

func (f *FakeHost) ensureParentsLocked(p string) {
	if f.Dirs == nil {
		f.Dirs = make(map[string]fs.FileMode)
	}
	for dir := path.Dir(p); dir != "/" && dir != "."; dir = path.Dir(dir) {
		if _, ok := f.Dirs[dir]; !ok {
			f.Dirs[dir] = 0o755
		}
	}
	f.Dirs["/"] = 0o755
}

func (f *FakeHost) resolveLocked(p string, followLast bool) (string, error) {
	p = cleanFakePath(p)
	const maxHops = 40
	for hops := 0; hops < maxHops; hops++ {
		if p == "/" {
			return "/", nil
		}
		parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
		cur := ""
		followed := false
		for i, part := range parts {
			cur = cur + "/" + part
			isLast := i == len(parts)-1
			if target, ok := f.Symlinks[cur]; ok && (followLast || !isLast) {
				if !path.IsAbs(target) {
					target = path.Join(path.Dir(cur), target)
				}
				rest := strings.Join(parts[i+1:], "/")
				if rest != "" {
					p = cleanFakePath(target + "/" + rest)
				} else {
					p = cleanFakePath(target)
				}
				followed = true
				break
			}
		}
		if !followed {
			return p, nil
		}
	}
	return "", &fs.PathError{Op: "resolve", Path: p, Err: errors.New("too many symbolic links")}
}

func (f *FakeHost) isDirLocked(p string) bool {
	if _, ok := f.Dirs[p]; ok {
		return true
	}
	prefix := p
	if prefix != "/" {
		prefix += "/"
	}
	for k := range f.Files {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	for k := range f.Symlinks {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	for k := range f.Dirs {
		if k != p && strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (f *FakeHost) ReadFile(p string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp, err := f.resolveLocked(p, true)
	if err != nil {
		return nil, err
	}
	data, ok := f.Files[rp]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	}
	return append([]byte(nil), data...), nil
}

func (f *FakeHost) WriteFile(p string, data []byte, perm fs.FileMode) error {
	f.mu.Lock()
	rp, err := f.resolveLocked(p, true)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	delete(f.Symlinks, rp)
	cp := append([]byte(nil), data...)
	f.Files[rp] = cp
	f.Modes[rp] = perm
	f.ensureParentsLocked(rp)
	hook := f.WriteHook
	f.mu.Unlock()
	if hook != nil {
		return hook(rp, cp)
	}
	return nil
}

func (f *FakeHost) AtomicWriteFile(p string, data []byte, perm fs.FileMode) error {
	return f.WriteFile(p, data, perm)
}

func (f *FakeHost) Stat(p string) (fs.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp, err := f.resolveLocked(p, true)
	if err != nil {
		return nil, err
	}
	return f.statExactLocked(rp, p)
}

func (f *FakeHost) Lstat(p string) (fs.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp, err := f.resolveLocked(p, false)
	if err != nil {
		return nil, err
	}
	return f.statExactLocked(rp, p)
}

func (f *FakeHost) statExactLocked(rp, orig string) (fs.FileInfo, error) {
	if target, ok := f.Symlinks[rp]; ok {
		return fakeFileInfo{
			name: path.Base(rp),
			size: int64(len(target)),
			mode: fs.ModeSymlink | 0o777,
			mod:  f.Clock,
		}, nil
	}
	if data, ok := f.Files[rp]; ok {
		mode := f.Modes[rp]
		if mode == 0 {
			mode = 0o644
		}
		return fakeFileInfo{
			name: path.Base(rp),
			size: int64(len(data)),
			mode: mode,
			mod:  f.Clock,
		}, nil
	}
	if f.isDirLocked(rp) {
		mode := f.Dirs[rp]
		if mode == 0 {
			mode = 0o755
		}
		return fakeFileInfo{
			name: path.Base(rp),
			mode: fs.ModeDir | mode,
			mod:  f.Clock,
		}, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: orig, Err: fs.ErrNotExist}
}

func (f *FakeHost) Readlink(p string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp, err := f.resolveLocked(p, false)
	if err != nil {
		return "", err
	}
	target, ok := f.Symlinks[rp]
	if !ok {
		return "", &fs.PathError{Op: "readlink", Path: p, Err: fs.ErrInvalid}
	}
	return target, nil
}

func (f *FakeHost) Symlink(oldname, newname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	np := cleanFakePath(newname)
	if _, ok := f.Files[np]; ok {
		return &fs.PathError{Op: "symlink", Path: newname, Err: fs.ErrExist}
	}
	if _, ok := f.Symlinks[np]; ok {
		return &fs.PathError{Op: "symlink", Path: newname, Err: fs.ErrExist}
	}
	f.Symlinks[np] = oldname
	f.ensureParentsLocked(np)
	return nil
}

func (f *FakeHost) ReadDir(p string) ([]fs.DirEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp, err := f.resolveLocked(p, true)
	if err != nil {
		return nil, err
	}
	if !f.isDirLocked(rp) {
		return nil, &fs.PathError{Op: "readdir", Path: p, Err: fs.ErrNotExist}
	}
	prefix := rp
	if prefix != "/" {
		prefix += "/"
	}
	children := make(map[string]fs.FileInfo)
	addChild := func(full string) {
		if !strings.HasPrefix(full, prefix) || full == rp {
			return
		}
		rest := strings.TrimPrefix(full, prefix)
		name, _, hasSub := strings.Cut(rest, "/")
		if name == "" {
			return
		}
		childPath := prefix + name
		if hasSub {
			if _, exists := children[name]; !exists {
				children[name] = fakeFileInfo{name: name, mode: fs.ModeDir | 0o755, mod: f.Clock}
			}
			return
		}
		if fi, err := f.statExactLocked(childPath, childPath); err == nil {
			children[name] = fi
		}
	}
	for k := range f.Files {
		addChild(k)
	}
	for k := range f.Symlinks {
		addChild(k)
	}
	for k := range f.Dirs {
		addChild(k)
	}
	names := make([]string, 0, len(children))
	for name := range children {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]fs.DirEntry, 0, len(names))
	for _, name := range names {
		out = append(out, fs.FileInfoToDirEntry(children[name]))
	}
	return out, nil
}

func (f *FakeHost) Glob(pattern string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := path.Match(pattern, ""); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	check := func(p string) {
		if ok, _ := path.Match(pattern, p); ok {
			seen[p] = struct{}{}
		}
	}
	for k := range f.Files {
		check(k)
	}
	for k := range f.Symlinks {
		check(k)
	}
	for k := range f.Dirs {
		check(k)
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

func (f *FakeHost) MkdirAll(p string, perm fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p = cleanFakePath(p)
	if f.Dirs == nil {
		f.Dirs = make(map[string]fs.FileMode)
	}
	f.Dirs[p] = perm
	f.ensureParentsLocked(p)
	return nil
}

func (f *FakeHost) Remove(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp := cleanFakePath(p)
	if _, ok := f.Symlinks[rp]; ok {
		delete(f.Symlinks, rp)
		return nil
	}
	if _, ok := f.Files[rp]; ok {
		delete(f.Files, rp)
		delete(f.Modes, rp)
		return nil
	}
	if _, ok := f.Dirs[rp]; ok {
		prefix := rp + "/"
		for k := range f.Files {
			if strings.HasPrefix(k, prefix) {
				return &fs.PathError{Op: "remove", Path: p, Err: errors.New("directory not empty")}
			}
		}
		for k := range f.Symlinks {
			if strings.HasPrefix(k, prefix) {
				return &fs.PathError{Op: "remove", Path: p, Err: errors.New("directory not empty")}
			}
		}
		delete(f.Dirs, rp)
		return nil
	}
	return &fs.PathError{Op: "remove", Path: p, Err: fs.ErrNotExist}
}

func (f *FakeHost) RemoveAll(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp := cleanFakePath(p)
	prefix := rp + "/"
	for k := range f.Files {
		if k == rp || strings.HasPrefix(k, prefix) {
			delete(f.Files, k)
			delete(f.Modes, k)
		}
	}
	for k := range f.Symlinks {
		if k == rp || strings.HasPrefix(k, prefix) {
			delete(f.Symlinks, k)
		}
	}
	for k := range f.Dirs {
		if k == rp || strings.HasPrefix(k, prefix) {
			delete(f.Dirs, k)
		}
	}
	return nil
}

func (f *FakeHost) Rename(oldpath, newpath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	op := cleanFakePath(oldpath)
	np := cleanFakePath(newpath)
	if data, ok := f.Files[op]; ok {
		delete(f.Files, op)
		delete(f.Symlinks, np)
		f.Files[np] = data
		if m, ok := f.Modes[op]; ok {
			delete(f.Modes, op)
			f.Modes[np] = m
		}
		f.ensureParentsLocked(np)
		return nil
	}
	if target, ok := f.Symlinks[op]; ok {
		delete(f.Symlinks, op)
		delete(f.Files, np)
		f.Symlinks[np] = target
		f.ensureParentsLocked(np)
		return nil
	}
	if _, ok := f.Dirs[op]; ok {
		prefix := op + "/"
		newFiles := make(map[string][]byte)
		newModes := make(map[string]fs.FileMode)
		for k, v := range f.Files {
			if strings.HasPrefix(k, prefix) {
				nk := np + strings.TrimPrefix(k, op)
				newFiles[nk] = v
				newModes[nk] = f.Modes[k]
				delete(f.Files, k)
				delete(f.Modes, k)
			}
		}
		for k, v := range newFiles {
			f.Files[k] = v
			f.Modes[k] = newModes[k]
		}
		f.Dirs[np] = f.Dirs[op]
		delete(f.Dirs, op)
		f.ensureParentsLocked(np)
		return nil
	}
	return &fs.PathError{Op: "rename", Path: oldpath, Err: fs.ErrNotExist}
}

func (f *FakeHost) Chmod(p string, perm fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp, err := f.resolveLocked(p, true)
	if err != nil {
		return err
	}
	if _, ok := f.Files[rp]; ok {
		f.Modes[rp] = perm
		return nil
	}
	if _, ok := f.Dirs[rp]; ok {
		f.Dirs[rp] = perm
		return nil
	}
	return &fs.PathError{Op: "chmod", Path: p, Err: fs.ErrNotExist}
}

func (f *FakeHost) Realpath(p string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp, err := f.resolveLocked(p, true)
	if err != nil {
		return "", err
	}
	if _, err := f.statExactLocked(rp, p); err != nil {
		return "", err
	}
	return rp, nil
}

func (f *FakeHost) Run(ctx context.Context, name string, args ...string) (ExecResult, error) {
	return f.RunWithEnv(ctx, nil, "", name, args...)
}

func (f *FakeHost) RunWithEnv(ctx context.Context, env []string, dir string, name string, args ...string) (ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return ExecResult{ExitCode: -1}, err
	}
	f.mu.Lock()
	f.Calls = append(f.Calls, ExecCall{
		Name: name,
		Args: append([]string(nil), args...),
		Env:  append([]string(nil), env...),
		Dir:  dir,
	})
	envHandler := f.ExecEnvHandler
	handler := f.ExecHandler
	f.mu.Unlock()

	if envHandler != nil {
		return envHandler(env, dir, name, args)
	}
	if handler != nil {
		return handler(name, args)
	}
	return ExecResult{}, nil
}

func (f *FakeHost) RunStreaming(ctx context.Context, name string, args ...string) (int, error) {
	res, err := f.Run(ctx, name, args...)
	return res.ExitCode, err
}

func (f *FakeHost) LookPath(file string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.LookPaths[file]; ok {
		return p, nil
	}
	return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
}

func (f *FakeHost) Geteuid() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.UID
}

func (f *FakeHost) Getenv(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Env[key]
}

func (f *FakeHost) Hostname() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.HostName == "" {
		return "fakehost", nil
	}
	return f.HostName, nil
}

func (f *FakeHost) KernelRelease() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Kernel == "" {
		return "", errors.New("kernel release unset")
	}
	return f.Kernel, nil
}

func (f *FakeHost) BootID() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Boot == "" {
		return "", os.ErrNotExist
	}
	return f.Boot, nil
}

func (f *FakeHost) Cmdline() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ProcCmdline, nil
}

func (f *FakeHost) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Clock
}

func (f *FakeHost) Sleep(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.SleepDuration += d
	f.Clock = f.Clock.Add(d)
}

func (f *FakeHost) IsTTY(_ int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.TTY
}

func (f *FakeHost) SystemdNotify(state string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.NotifyStates = append(f.NotifyStates, state)
	return nil
}

func (f *FakeHost) IsUnitActive(_ context.Context, unit string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.UnitsActive[unit], nil
}

func (f *FakeHost) IsUnitEnabled(_ context.Context, unit string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.UnitsEnabled[unit], nil
}

func (f *FakeHost) SysfsPath(elem ...string) string {
	root := f.SysfsRoot
	if root == "" {
		root = "/sys"
	}
	return filepath.Join(append([]string{root}, elem...)...)
}

func (f *FakeHost) ProcPath(elem ...string) string {
	root := f.ProcRoot
	if root == "" {
		root = "/proc"
	}
	return filepath.Join(append([]string{root}, elem...)...)
}

func (f *FakeHost) RootPath(elem ...string) string {
	root := f.RootDir
	if root == "" {
		root = "/"
	}
	return filepath.Join(append([]string{root}, elem...)...)
}

func (f *FakeHost) acquireLock(p string) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Locks == nil {
		f.Locks = make(map[string]bool)
	}
	p = cleanFakePath(p)
	if f.Locks[p] {
		return nil, ErrBusy
	}
	f.Locks[p] = true
	released := false
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if released {
			return
		}
		released = true
		delete(f.Locks, p)
	}, nil
}

type fakeFileInfo struct {
	name string
	size int64
	mode fs.FileMode
	mod  time.Time
}

func (i fakeFileInfo) Name() string       { return i.name }
func (i fakeFileInfo) Size() int64        { return i.size }
func (i fakeFileInfo) Mode() fs.FileMode  { return i.mode }
func (i fakeFileInfo) ModTime() time.Time { return i.mod }
func (i fakeFileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fakeFileInfo) Sys() any           { return nil }
