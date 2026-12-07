#!/bin/sh
# SPDX-License-Identifier: MIT
# guest-tools/linux/install.sh and uninstall.sh with stand-ins for pattern_apply.py, update-initramfs, systemctl,
# ldconfig, the package managers, nvidia-uninstall and NVIDIA's guest driver installer: the setting and the driver
# files (one question for the set), a second run that changes nothing, the Blackwell value, the driver from the disc
# (checked against its MANIFEST), the newest installer by version, replace / patch / skip of an installed driver
# (--existing, the defaults, a driver from a package), all or nothing when a file does not match, a file without the
# code of its rows skipped while the others are patched, prerequisites
# installed after one confirmation (apt, dnf, zypper, pacman), the desktop stopped and started again, nouveau, the
# installer log of this run only, the execute bit of NVIDIA's DKMS pahole.sh, and uninstall with and without --keep-driver.
set -u
here=$(CDPATH="" cd -- "$(dirname -- "$0")" && pwd)
src=$here/../../guest-tools/linux
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT INT TERM
fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1"; fail=1; }
sum() { sha256sum "$1" | cut -d' ' -f1; }
check() { if eval "$2"; then ok "$1"; else bad "$1"; fi; }

mkdir -p "$t/tools/linux" "$t/bin" "$t/modprobe" "$t/empty"
cp "$src/install.sh" "$src/uninstall.sh" "$src/driver-files.sh" "$src/driver-file.sh" "$t/tools/linux/"
# pattern_apply.py: version 999.2 has no row; a file holding MISMATCH is refused; a file holding NOCODE is skipped (a
# warning, no output file); otherwise PATCHED is appended once
cat >"$t/tools/linux/pattern_apply.py" <<'PY'
import shutil, sys
_, rows, ver, *files = sys.argv
if ver == "999.2":
    sys.exit(3)
for src, dst in zip(files[::2], files[1::2]):
    if b"MISMATCH" in open(src, "rb").read():
        print("refused: line 1: bytes at +16 are neither old nor new in every match", file=sys.stderr)
        sys.exit(2)
for src, dst in zip(files[::2], files[1::2]):
    if b"NOCODE" in open(src, "rb").read():
        print(f"warning: {src}: line 1: 0 matches, expected 1; skipping this file, it is left unchanged", file=sys.stderr)
        continue
    shutil.copyfile(src, dst)
    if not open(src, "rb").read().endswith(b"PATCHED\n"):
        open(dst, "ab").write(b"PATCHED\n")
PY
printf 'nvidia-gridd\t999\t00\t0\t00\t01\t1\nlibcuda.so.*\t999\t00\t0\t00\t01\t1\nnvidia-gridd\t997\t-\t-\t-\t-\t-\n' >"$t/tools/driver-rows.tsv"
ev=$t/events   # every stand-in appends one line here, in order
stub() { cat >"$t/bin/$1"; chmod +x "$t/bin/$1"; }
stub update-initramfs <<EOF
#!/bin/sh
echo "update-initramfs \$*" >>$ev
EOF
stub systemctl <<EOF
#!/bin/sh
echo "systemctl \$*" >>$ev
case \$1 in is-active) [ -e $t/dm ] ;; *) exit 0 ;; esac
EOF
# the loader: the 64-bit libcuda.so.1 when a driver is installed ($t/have-driver), the 32-bit C library when $t/libc32
stub ldconfig <<EOF
#!/bin/sh
[ -e $t/have-driver ] && printf '\tlibcuda.so.1 (libc6,x86-64) => $t/libcuda.so.1\n'
[ -e $t/libc32 ] && printf '\tlibc.so.6 (libc6) => /lib32/libc.so.6\n'
exit 0
EOF
# modinfo: the nvidia module of the running kernel is there unless $t/nomod (a kernel update without dkms); its license
# is NVIDIA's (the proprietary module) unless $t/license names another; drm_display_helper is present unless $t/nodrm exists
# (and per-kernel $t/mod/<kv>/drm-ok satisfies it after linux-modules-extra-<kv> is installed).
stub modinfo <<EOF
#!/bin/sh
case "\$*" in
*drm_display_helper*)
	kv=''
	if [ "\$1" = "-k" ]; then kv=\$2; fi
	if [ -n "\$kv" ] && [ -e "$t/mod/\$kv/drm-ok" ]; then exit 0; fi
	[ -e $t/nodrm ] && exit 1
	exit 0 ;;
esac
[ -e $t/nomod ] && exit 1
case "\$*" in *"-F license"*) if [ -e $t/license ]; then cat $t/license; else echo NVIDIA; fi ;; esac
exit 0
EOF
stub nvidia-smi <<'EOF'
#!/bin/sh
exit 9
EOF
stub nvidia-uninstall <<EOF
#!/bin/sh
echo "nvidia-uninstall \$* gridd=\$(tail -n1 $t/nvidia-gridd)" >>$ev
rm -f $t/have-driver
EOF
stub dkms <<EOF
#!/bin/sh
echo "dkms \$*" >>$ev
[ -n "\${GS_TEST_DKMS_RC:-}" ] && exit "\$GS_TEST_DKMS_RC"
exit 0
EOF
# provide: what a package manager's install brings (the build tools, the headers, the 32-bit C library)
cat >"$t/provide" <<EOF
mkdir -p $t/pre $t/mod/\$GS_KERNEL/build
for b in cc make dkms python3; do printf '#!/bin/sh\n' >$t/pre/\$b; chmod +x $t/pre/\$b; done
[ -e $t/noheaders ] || : >$t/mod/\$GS_KERNEL/build/Makefile
for arg in "\$@"; do
	case \$arg in
	linux-headers-*)
		kv=\${arg#linux-headers-}
		[ -e $t/noheaders ] && [ "\$kv" = "\$GS_KERNEL" ] && continue
		mkdir -p "$t/mod/\$kv/build"
		: >"$t/mod/\$kv/build/Makefile" ;;
	linux-modules-extra-*)
		kv=\${arg#linux-modules-extra-}
		mkdir -p "$t/mod/\$kv"
		: >"$t/mod/\$kv/drm-ok" ;;
	elfutils-libelf-devel)
		: >$t/rpm-elfutils ;;
	kernel-devel-*)
		kv=\${arg#kernel-devel-}
		[ -e $t/noheaders ] && [ "\$kv" = "\$GS_KERNEL" ] && continue
		mkdir -p "$t/mod/\$kv/build"
		: >"$t/mod/\$kv/build/Makefile" ;;
	kernel-*-devel | *-headers)
		if [ -d "\${GS_BOOT_DIR:-}" ]; then
			for img in "\$GS_BOOT_DIR"/vmlinuz-*; do
				[ -f "\$img" ] || continue
				kv=\$(basename -- "\$img")
				kv=\${kv#vmlinuz-}
				case \$kv in *.old | *rescue* | *.bak) continue ;; esac
				[ -e $t/noheaders ] && [ "\$kv" = "\$GS_KERNEL" ] && continue
				mkdir -p "$t/mod/\$kv/build"
				: >"$t/mod/\$kv/build/Makefile"
			done
		fi ;;
	esac
done
if [ "\$#" = 0 ]; then
	: >$t/rpm-elfutils
	: >$t/libc32
else
	for arg in "\$@"; do
		case \$arg in libc6:i386 | glibc.i686 | glibc-32bit | lib32-glibc) : >$t/libc32 ;; esac
	done
fi
EOF
stub apt-cache <<EOF
#!/bin/sh
if [ "\$1" = policy ]; then
	shift
	[ "\$1" = "--" ] && shift
	if [ -e $t/apt-missing ] && grep -qxF "\$1" $t/apt-missing; then
		printf 'N: Unable to locate package %s\n' "\$1" >&2
		exit 0
	fi
	printf '%s:\n  Installed: (none)\n  Candidate: 1.0-1\n' "\$1"
	exit 0
fi
exit 0
EOF
stub apt-get <<EOF
#!/bin/sh
echo "apt-get \$*" >>$ev
[ "\$1" = install ] && sh $t/provide "\$@"
exit 0
EOF
stub dnf <<EOF
#!/bin/sh
if [ "\$1" = info ]; then
	[ -e $t/dnf-no-elfutils ] && [ "\$2" = elfutils-libelf-devel ] && exit 1
	exit 0
fi
echo "dnf \$*" >>$ev
[ "\$1" = install ] && sh $t/provide "\$@"
exit 0
EOF
stub zypper <<EOF
#!/bin/sh
if [ "\$1" = "--non-interactive" ] && [ "\$2" = se ]; then
	[ -e $t/zypper-no-dkms ] && [ "\$4" = dkms ] && exit 104
	exit 0
fi
echo "zypper \$*" >>$ev
[ "\$2" = install ] && sh $t/provide "\$@"
exit 0
EOF
stub pacman <<EOF
#!/bin/sh
case \$1 in
-Qoq) echo linux-lts; exit 0 ;;
-Si) [ -e $t/pacman-no-multilib ] && [ "\$2" = lib32-glibc ] && exit 1; exit 0 ;;
esac
echo "pacman \$*" >>$ev
[ "\$1" = -S ] && sh $t/provide "\$@"
exit 0
EOF
stub dpkg <<EOF
#!/bin/sh
case \$1 in --print-foreign-architectures) exit 0 ;; esac
echo "dpkg \$*" >>$ev
EOF
# a driver from a package ($t/pkgdrv): dpkg-query and rpm name the package that owns libcuda
stub dpkg-query <<EOF
#!/bin/sh
[ -e $t/pkgdrv ] && case \$3 in *libcuda*) echo "nvidia-linux-grid-580: \$3"; exit 0 ;; esac
exit 1
EOF
stub rpm <<EOF
#!/bin/sh
if [ "\$1" = -q ] && [ "\$2" = elfutils-libelf-devel ]; then
	[ -e $t/rpm-elfutils ] && exit 0
	exit 1
fi
[ -e $t/pkgdrv ] && case \$5 in *libcuda*) echo nvidia-linux-grid-580; exit 0 ;; esac
exit 1
EOF
# NVIDIA's installer: records its name and arguments, writes $GS_TEST_LOG to its log when set, then installs
# libcuda.so.<its version> (or exits $GS_TEST_IRC)
mkrun() {   # mkrun <path>
	cat >"$1" <<EOF
echo "installer \$(basename "\$0") \$*" >>$ev
[ -n "\${GS_TEST_LOG:-}" ] && printf '%s\n' "\$GS_TEST_LOG" >"\$GS_INSTALLER_LOG"
[ -n "\${GS_TEST_IRC:-}" ] && exit "\$GS_TEST_IRC"
v=\${0##*x86_64-}; v=\${v%-grid.run}
printf 'cuda\n' >$t/libcuda.so.\$v; ln -sf libcuda.so.\$v $t/libcuda.so.1; : >$t/have-driver
EOF
}
mkdisc() {   # mkdisc <version>: the disc's nvidia/ folder with the Linux driver and its MANIFEST line
	rm -rf "$t/disc"
	mkdir -p "$t/disc/linux"
	mkrun "$t/disc/linux/NVIDIA-Linux-x86_64-$1-grid.run"
	printf 'linux\t%s\t%s\n' "$1" "$(sum "$t/disc/linux/NVIDIA-Linux-x86_64-$1-grid.run")" >"$t/disc/MANIFEST"
}
export PATH=$t/bin:$PATH GS_STATE_DIR=$t/state GS_GRIDD=$t/nvidia-gridd GS_DRIVER_VERSION=999.1 GS_MODPROBE_DIR=$t/modprobe \
	GS_XMODDIRS=$t/xnone GS_DISC_DIR=$t/disc GS_PKG=none GS_PCI_DEVICES_DIR=$t/empty \
	GS_KERNEL=9.9.9-test GS_BOOT_DIR=$t/boot GS_MODULES_DIR=$t/mod GS_PREREQ_PATH=$t/pre GS_SESSION_TYPE=tty GS_SYSMOD=$t/sysmod \
	GS_INSTALLER_LOG=$t/nvidia-installer.log GS_USR_SRC=$t/usrsrc GS_EFIVARS_DIR=$t/efivars
conf=$t/modprobe/nvidia-vgpu-guest.conf
state=$t/state
mkdir -p "$t/xnone"
fresh() {
	rm -rf "$conf" "$state" "$ev" "$t/disc" "$t/dm" "$t/pkgdrv" "$t/pre" "$t/mod" "$t/boot" "$t/apt-missing" "$t/sysmod" "$t/noheaders" "$t"/libcuda.so.* \
		"$t/license" "$t/nvidia-installer.log" "$t/usrsrc" "$t/nodrm" "$t/dnf-no-elfutils" "$t/rpm-elfutils" "$t/zypper-no-dkms" "$t/pacman-no-multilib" "$t/efivars"
	mkdir -p "$t/boot"
	: >"$ev"
	GS_KERNEL=9.9.9-test sh "$t/provide"
	printf 'gridd\n' >"$t/nvidia-gridd"
	printf 'cuda\n' >"$t/libcuda.so.999.1"
	ln -s libcuda.so.999.1 "$t/libcuda.so.1"
	: >"$t/have-driver"
}
fresh
og=$(sum "$t/nvidia-gridd")
inst() { sh "$t/tools/linux/install.sh" "$@" >"$t/out" 2>&1; }
uninst() { sh "$t/tools/linux/uninstall.sh" "$@" >"$t/out" 2>&1; }
nodrv() { rm -f "$t/have-driver" "$t"/libcuda.so.*; }   # no NVIDIA driver installed (use with env -u GS_DRIVER_VERSION)
patched() { [ "$(tail -n1 "$1")" = PATCHED ]; }

# interactive y / n: the setting is applied, the driver files (one question for the set) are skipped and the summary says so
printf 'y\nn\n' | sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
check "interactive y/n applies the setting, skips the driver files and summarises" \
	'[ -f "$conf" ] && [ "$(sum "$t/nvidia-gridd")" = "$og" ] && ! patched "$t/libcuda.so.999.1" && grep -q "Skipped:" "$t/out" &&
	grep -q "The driver files stay as NVIDIA shipped them" "$t/out" && grep -q "Restart the VM" "$t/out" &&
	grep -q "guest kernel driver is not modified" "$t/out" && grep -q "nothing of theirs keeps running" "$t/out" &&
	! grep -q "What should the tools do" "$t/out"'

# y / y: both files are patched with one question
fresh
printf 'y\ny\n' | sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
check "one question patches every driver file" 'patched "$t/nvidia-gridd" && patched "$t/libcuda.so.999.1" && [ "$(grep -c "this step?" "$t/out")" = 2 ]'

# a: yes to this and every later step
fresh
printf 'a\n' | sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
check "a answers yes to every remaining step" '[ -f "$conf" ] && patched "$t/nvidia-gridd" && patched "$t/libcuda.so.999.1"'

# n to everything: nothing changes, each skipped step says what will not work
fresh
printf 'n\nn\n' | sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
check "n to every step changes nothing and says what will not work" \
	'[ ! -e "$conf" ] && [ "$(sum "$t/nvidia-gridd")" = "$og" ] && grep -q "GPU will not work" "$t/out" && grep -q "No VM restart is needed" "$t/out"'

# --yes applies everything with the explanations, never reads stdin; a second run changes nothing
fresh
inst --yes </dev/null
rc1=$?
cp "$t/out" "$t/out1"
sc=$(sum "$conf") sg=$(sum "$t/nvidia-gridd")
inst --yes </dev/null
check "--yes applies all steps with a log, a second run changes nothing and says so" \
	'[ "$rc1" = 0 ] && patched "$t/nvidia-gridd" && grep -q "Solves:" "$t/out1" && grep -q "nvidia-gridd already patched" "$t/out" &&
	[ "$(sum "$conf")" = "$sc" ] && [ "$(sum "$t/nvidia-gridd")" = "$sg" ] && [ "$(grep -c update-initramfs "$ev")" = 1 ]'

# unrecognized driver version: a warning, exit 0, the setting is written, the files are untouched
fresh
GS_DRIVER_VERSION=999.2 inst --yes </dev/null
rc=$?
check "unrecognized driver version: exit 0, files untouched" \
	'[ "$rc" = 0 ] && [ -f "$conf" ] && [ "$(sum "$t/nvidia-gridd")" = "$og" ] && grep -q "not recognized; the guest tools have nothing to apply" "$t/out"'

# a supported version whose files need no change (a row with the pattern -): exit 0, the setting is written, the files are
# untouched and the summary says so rather than that the version is not recognized
fresh
GS_DRIVER_VERSION=997.1 inst --yes </dev/null
rc=$?
check "a version whose files need no change: exit 0, setting written, files untouched" \
	'[ "$rc" = 0 ] && [ -f "$conf" ] && [ "$(sum "$t/nvidia-gridd")" = "$og" ] && grep -q "nvidia-gridd needs no change on driver 997.1" "$t/out" &&
	! grep -q "not recognized" "$t/out"'

# a file that does not match its rows: every file is checked first, nothing changes (not even the setting), exit 1
fresh
printf 'MISMATCH\n' >>"$t/nvidia-gridd"
inst --yes </dev/null
rc=$?
check "a file that does not match: nothing changes, not even the setting, and the file is named" \
	'[ "$rc" = 1 ] && [ ! -e "$conf" ] && ! patched "$t/libcuda.so.999.1" && [ ! -e "$state" ] &&
	grep -q "  - $t/nvidia-gridd: line 1: bytes at +16 are neither old nor new in every match" "$t/out" && grep -q "nothing was changed" "$t/out"'

# a file without the code of its rows (a newer build): it is skipped and named under Skipped, the setting and the other
# files are applied, exit 0
fresh
printf 'NOCODE\n' >>"$t/nvidia-gridd"
sg=$(sum "$t/nvidia-gridd")
inst --yes </dev/null
rc=$?
check "a file without the code of its rows: skipped and named, the others patched, exit 0" \
	'[ "$rc" = 0 ] && [ -f "$conf" ] && patched "$t/libcuda.so.999.1" && [ "$(sum "$t/nvidia-gridd")" = "$sg" ] &&
	grep -qF "$t/nvidia-gridd (does not match the expected binary pattern for driver 999.1 (line 1: 0 matches, expected 1); left unchanged)" "$t/out"'

# end of input counts as no: nothing changes, exit 0
fresh
sh "$t/tools/linux/install.sh" </dev/null >"$t/out" 2>&1
rc=$?
check "end of input counts as no" '[ "$rc" = 0 ] && [ ! -e "$conf" ] && [ "$(sum "$t/nvidia-gridd")" = "$og" ] && ! grep -q update-initramfs "$ev"'

# the driver setting always carries both RMSetVgpuGspPluginOffloadMode=0 and Rm4598628=0xbf5ae9c6 on Linux guests
fresh
inst --yes </dev/null
inst --yes </dev/null
check "Linux guest setting always includes RMSetVgpuGspPluginOffloadMode=0 and Rm4598628, a re-run changes nothing" \
	'grep -qxF "options nvidia NVreg_RegistryDwords=\"RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6\"" "$conf" && [ "$(grep -c update-initramfs "$ev")" = 1 ] && grep -q "No VM restart is needed" "$t/out"'

# a failed initramfs rebuild is reported with what to run, exit 1, and the driver files are still patched
fresh
mkdir -p "$t/bin2"
printf '#!/bin/sh\nexit 1\n' >"$t/bin2/update-initramfs"
chmod +x "$t/bin2/update-initramfs"
PATH=$t/bin2:$PATH inst --yes </dev/null
rc=$?
check "a failed initramfs rebuild is reported and the run goes on" \
	'[ "$rc" = 1 ] && [ -f "$conf" ] && patched "$t/nvidia-gridd" && grep -q "'"'update-initramfs -u -k all'"' failed: run it again yourself" "$t/out"'

# invalid or empty answer to [y]es / [n]o / [a]ll prints a one-line hint and re-prompts
fresh
printf '\nwat\nn\nn\n' | inst
rc=$?
check "invalid answer to [y]es / [n]o / [a]ll prints hint" \
	'[ "$rc" = 0 ] && [ "$(grep -c "Answer y, n, or a\." "$t/out")" = 2 ]'

# libraries the X driver loads are missing: it is patched like the others and the summary names the libraries
fresh
mkdir -p "$t/x"
printf 'xdrv\n' >"$t/x/nvidia_drv.so"
printf 'nvidia_drv.so\t999\t00\t0\t00\t01\t1\n' >>"$t/tools/driver-rows.tsv"
printf '#!/bin/sh\nprintf "\\tlibcrypto.so.3 => not found\\n"\n' >"$t/bin/ldd"
chmod +x "$t/bin/ldd"
GS_XMODDIRS=$t/x inst --yes </dev/null
rc=$?
rm -f "$t/bin/ldd"
check "missing X driver libraries: the X driver is patched and the summary names them" \
	'[ "$rc" = 0 ] && patched "$t/x/nvidia_drv.so" && sed -n "/^Notes:/,\$p" "$t/out" | grep -q "the X driver $t/x/nvidia_drv.so needs these libraries, which are not installed: libcrypto.so.3; install them with your package manager"'
sed -i '/^nvidia_drv.so/d' "$t/tools/driver-rows.tsv"

# ---- NVIDIA's driver when none is installed

# an installer outside the disc is never offered: the tools look only on the disc
fresh
nodrv
mkdir -p "$t/dl"
mkrun "$t/dl/NVIDIA-Linux-x86_64-999.159.03-grid.run"
(cd "$t/dl" && printf '\n' | env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" >"$t/out" 2>&1)
rc=$?
check "no driver and none on the disc: no installer is offered or run" \
	'! grep -q "^installer" "$ev" && [ "$rc" = 1 ] && grep -q "this disc carries no NVIDIA guest driver" "$t/out"'

# n at the question does not install; a failing installer stops the run with its exit code
fresh
nodrv
mkdisc 999.1
printf 'n\n' | env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc1=$?
check "n does not run the disc's installer" \
	'! grep -q "^installer" "$ev" && [ "$rc1" = 1 ] && grep -q "NVIDIA.s guest driver is not installed" "$t/out"'
printf '\n' | env -u GS_DRIVER_VERSION GS_TEST_IRC=7 sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc=$?
check "a failing installer stops the run with its exit code" \
	'[ "$rc" = 7 ] && [ ! -e "$conf" ] && grep -q "NVIDIA.s installer failed (exit 7)" "$t/out" && ! grep -q "needs the kernel header" "$t/out"'

# a kernel header the guest kernel no longer has: the message names it and says which kernel to use
printf '\n' | env -u GS_DRIVER_VERSION GS_TEST_IRC=1 GS_TEST_LOG='nv-linux.h:1774:10: fatal error: linux/of_gpio.h: No such file or directory' \
	sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc=$?
check "a missing kernel header: the message names it and says to use an older kernel" \
	'[ "$rc" = 1 ] && grep -q "does not build on kernel 9.9.9-test: it needs the kernel header linux/of_gpio.h" "$t/out" &&
	grep -q "Start the VM with an older kernel (on a rolling distribution, its LTS kernel)" "$t/out"'

# the log of an earlier run (the installer failed before it wrote its own) is not read
touch -d '2020-01-01' "$t/nvidia-installer.log"
printf '\n' | env -u GS_DRIVER_VERSION GS_TEST_IRC=1 sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc=$?
rm -f "$t/nvidia-installer.log"
check "a stale installer log does not give the missing-header message" \
	'[ "$rc" = 1 ] && grep -q "NVIDIA.s installer failed (exit 1)" "$t/out" && ! grep -q "needs the kernel header" "$t/out"'

# nouveau in use: the failed installer is followed by an initramfs rebuild and "restart, then run again"
mkdir -p "$t/sysmod/nouveau"
printf '\n' | env -u GS_DRIVER_VERSION GS_TEST_IRC=1 sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc=$?
check "nouveau in use: the initramfs is rebuilt and the message says to restart and run again" \
	'[ "$rc" = 1 ] && grep -q "nouveau driver is in use" "$t/out" && grep -q "Restart the VM, then run install.sh again" "$t/out" && grep -q update-initramfs "$ev"'

# from the disc: --yes installs it (MANIFEST checked) and runs every step; a second run changes nothing and asks nothing
fresh
nodrv
mkdisc 999.1
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "--yes installs the disc's driver, then the setting and the files" \
	'[ "$rc" = 0 ] && [ "$(grep -c "^installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary --dkms$" "$ev")" = 1 ] && [ -f "$conf" ] &&
	patched "$t/nvidia-gridd" && grep -q "NVIDIA.s guest driver 999.1 installed from $t/disc/linux/" "$t/out"'
: >"$ev"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" </dev/null >"$t/out" 2>&1
check "a second run with the disc's driver installed changes nothing and asks nothing" \
	'! grep -q "installer\|update-initramfs" "$ev" && ! grep -q "What should the tools do\|this step?" "$t/out" && grep -q "already patched" "$t/out"'

# a disc driver whose SHA-256 does not match its MANIFEST is not used
fresh
nodrv
mkdisc 999.1
echo '# changed' >>"$t/disc/linux/NVIDIA-Linux-x86_64-999.1-grid.run"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
check "a disc driver that does not match its MANIFEST is not run" \
	'! grep -q "^installer" "$ev" && grep -q "does not match the SHA-256 in $t/disc/MANIFEST" "$t/out"'

# ---- an installed driver and a disc driver

# versions differ: --yes replaces (originals back first, nvidia-uninstall, then the disc's installer) and patches the new driver
fresh
inst --yes </dev/null   # driver 999.1 patched
mkdisc 999.3
: >"$ev"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "--yes replaces a driver of another version: originals back, removed, installed, patched" \
	'[ "$rc" = 0 ] && grep -q -- "--yes chooses replace" "$t/out" &&
	[ "$(grep -n "^nvidia-uninstall --silent gridd=gridd$" "$ev" | cut -d: -f1)" -lt "$(grep -n "^installer NVIDIA-Linux-x86_64-999.3" "$ev" | cut -d: -f1)" ] &&
	patched "$t/libcuda.so.999.3" && [ ! -e "$state/999.1" ] && [ -d "$state/999.3" ]'

# the same version, but no nvidia module for the running kernel (a kernel update without dkms): --yes installs it again
fresh
inst --yes </dev/null
mkdisc 999.1
: >"$t/nomod"
: >"$ev"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
rm -f "$t/nomod"
check "no module for the running kernel: the same version is installed again" \
	'[ "$rc" = 0 ] && grep -q "not built for the running kernel 9.9.9-test" "$t/out" && grep -q "^nvidia-uninstall" "$ev" && grep -q "^installer NVIDIA-Linux-x86_64-999.1" "$ev" && patched "$t/nvidia-gridd"'

# versions differ, a person answers: the question shows replace as the default; s leaves the driver alone
fresh
mkdisc 999.3
printf 's\ny\n' | env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
check "versions differ: the question defaults to replace; s leaves the driver and its files alone" \
	'grep -q "NVIDIA driver 999.1 is installed; this disc carries 999.3." "$t/out" && grep -q "\[R/p/s\]" "$t/out" &&
	! grep -q "^installer\|^nvidia-uninstall" "$ev" && ! patched "$t/nvidia-gridd" && [ -f "$conf" ]'

# the same version, not patched: the default is patch (Enter), no driver is removed
fresh
mkdisc 999.1
printf '\na\n' | env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
check "the same version: the question defaults to patch, Enter patches" \
	'grep -q "\[r/P/s\]" "$t/out" && patched "$t/nvidia-gridd" && ! grep -q "^installer\|^nvidia-uninstall" "$ev"'

# --existing=replace with the same version replaces; --existing=patch with another version patches
fresh
mkdisc 999.1
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes --existing=replace </dev/null >"$t/out" 2>&1
check "--existing=replace replaces a driver of the same version" 'grep -q "^nvidia-uninstall" "$ev" && grep -q "^installer" "$ev"'
fresh
mkdisc 999.3
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes --existing=patch </dev/null >"$t/out" 2>&1
check "--existing=patch patches a driver of another version" '! grep -q "^installer\|^nvidia-uninstall" "$ev" && patched "$t/libcuda.so.999.1"'
fresh
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes --existing=replace </dev/null >"$t/out" 2>&1
rc=$?
check "--existing=replace without a driver on the disc stops and changes nothing" '[ "$rc" = 1 ] && [ ! -e "$conf" ] && grep -q "no NVIDIA driver to replace it with" "$t/out"'
sh "$t/tools/linux/install.sh" --existing=other </dev/null >/dev/null 2>&1
rc1=$?
sh "$t/tools/linux/install.sh" --keep-driver </dev/null >/dev/null 2>&1
rc2=$?
check "a wrong --existing value and --keep-driver on install are usage errors" '[ "$rc1" = 2 ] && [ "$rc2" = 2 ]'

# ---- NVIDIA's open kernel module installed (license Dual MIT/GPL): replaced with the disc's driver, never patched

# a person presses Enter: replace is the default, the driver is removed and the disc's installed with the proprietary type
fresh
mkdisc 999.1
echo "Dual MIT/GPL" >"$t/license"
printf '\na\n' | env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc=$?
check "open module, Enter: replace (the default) installs the proprietary module" \
	'[ "$rc" = 0 ] && grep -q "open kernel module is installed. This host needs" "$t/out" && grep -q "\[R/p/s\]" "$t/out" &&
	[ "$(grep -n "^nvidia-uninstall" "$ev" | cut -d: -f1)" -lt "$(grep -n "^installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary --dkms$" "$ev" | cut -d: -f1)" ]'

# --yes replaces it
fresh
mkdisc 999.1
echo "Dual MIT/GPL" >"$t/license"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "open module, --yes: replace" \
	'[ "$rc" = 0 ] && grep -q -- "--yes chooses replace" "$t/out" && grep -q "^nvidia-uninstall" "$ev" &&
	grep -q "^installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary --dkms$" "$ev"'

# --existing=patch: refused, exit 1, nothing changed
fresh
mkdisc 999.1
echo "Dual MIT/GPL" >"$t/license"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes --existing=patch </dev/null >"$t/out" 2>&1
rc=$?
check "open module, --existing=patch: refused with the way out, nothing changed" \
	'[ "$rc" = 1 ] && grep -q "this host needs NVIDIA.s proprietary kernel module; the driver" "$t/out" &&
	grep -q -- "--kernel-module-type=proprietary" "$t/out" && [ ! -e "$conf" ] && [ "$(sum "$t/nvidia-gridd")" = "$og" ] &&
	! grep -q "^installer\|^nvidia-uninstall\|update-initramfs" "$ev"'

# no driver on the disc: refused, exit 1, nothing changed
fresh
echo "Dual MIT/GPL" >"$t/license"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "open module, no driver on the disc: refused with the way out, nothing changed" \
	'[ "$rc" = 1 ] && grep -q "Run install.sh again with --existing=replace" "$t/out" && [ ! -e "$conf" ] &&
	[ "$(sum "$t/nvidia-gridd")" = "$og" ] && ! grep -q "^installer\|^nvidia-uninstall\|update-initramfs" "$ev"'

# s: refused like patch, exit 1, nothing changed
fresh
mkdisc 999.1
echo "Dual MIT/GPL" >"$t/license"
printf 's\n' | env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc=$?
check "open module, s: refused with the way out, nothing changed" \
	'[ "$rc" = 1 ] && grep -q "this host needs NVIDIA.s proprietary kernel module; the driver" "$t/out" && [ ! -e "$conf" ] &&
	[ "$(sum "$t/nvidia-gridd")" = "$og" ] && ! grep -q "^installer\|^nvidia-uninstall\|update-initramfs" "$ev"'

# NVIDIA's proprietary module: the same version still defaults to patch
fresh
mkdisc 999.1
echo NVIDIA >"$t/license"
printf '\na\n' | env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
check "proprietary module, the same version: patch stays the default" \
	'grep -q "\[r/P/s\]" "$t/out" && patched "$t/nvidia-gridd" && ! grep -q "open kernel module" "$t/out" && ! grep -q "^installer\|^nvidia-uninstall" "$ev"'

# a driver from a package: replace removes it with the package manager (apt and dnf), not with nvidia-uninstall
for pm in apt dnf; do
	fresh
	mkdisc 999.3
	: >"$t/pkgdrv"
	env -u GS_DRIVER_VERSION GS_PKG=$pm sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
	case $pm in apt) want="apt-get remove -y nvidia-linux-grid-580" ;; dnf) want="dnf remove -y nvidia-linux-grid-580" ;; esac
	check "$pm: a driver from a package is removed with the package manager before the disc's driver" \
		'grep -qx "$want" "$ev" && ! grep -q "^nvidia-uninstall" "$ev" && grep -q "^installer NVIDIA-Linux-x86_64-999.3" "$ev"'
done

# ---- NVIDIA's DKMS source: pahole.sh without its execute bit gets it, once, for an installed and a newly installed driver
fresh
mkdir -p "$t/usrsrc/nvidia-999.1"
printf '#!/bin/sh\n' >"$t/usrsrc/nvidia-999.1/pahole.sh"
chmod 0644 "$t/usrsrc/nvidia-999.1/pahole.sh"
inst --yes </dev/null
rc=$?
check "an installed driver: pahole.sh 0644 is made executable, with an applied line" \
	'[ "$rc" = 0 ] && [ "$(stat -c %a "$t/usrsrc/nvidia-999.1/pahole.sh")" = 755 ] && grep -q "NVIDIA.s DKMS source: pahole.sh made executable" "$t/out"'
touch -d '2020-01-01' "$t/usrsrc/nvidia-999.1/pahole.sh"
inst --yes </dev/null
check "pahole.sh already executable: untouched, no line" \
	'[ "$(stat -c %a "$t/usrsrc/nvidia-999.1/pahole.sh")" = 755 ] && [ "$(stat -c %Y "$t/usrsrc/nvidia-999.1/pahole.sh")" = "$(date -d 2020-01-01 +%s)" ] &&
	! grep -q "pahole.sh" "$t/out"'
fresh
nodrv
mkdisc 999.1
mkdir -p "$t/usrsrc/nvidia-999.1"
printf '#!/bin/sh\n' >"$t/usrsrc/nvidia-999.1/pahole.sh"
chmod 0644 "$t/usrsrc/nvidia-999.1/pahole.sh"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
check "a driver installed from the disc: pahole.sh is made executable" \
	'[ "$(stat -c %a "$t/usrsrc/nvidia-999.1/pahole.sh")" = 755 ] && grep -q "NVIDIA.s DKMS source: pahole.sh made executable" "$t/out"'

# ---- prerequisites, one confirmation for the list

# apt: every prerequisite missing; the list and the commands are printed, one Enter installs them, then the driver
fresh
nodrv
mkdisc 999.1
rm -rf "$t/pre" "$t/mod" "$t/libc32"
printf '\n\na\n' | env -u GS_DRIVER_VERSION GS_PKG=apt sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc=$?
check "apt: the missing prerequisites are listed, installed after one confirmation, then the driver" \
	'[ "$rc" = 0 ] && grep -q "Missing: python3, a C compiler and make, the headers of the running kernel 9.9.9-test, dkms, the 32-bit C library" "$t/out" &&
	grep -q "Runs: dpkg --add-architecture i386; apt-get update; apt-get install -y python3 build-essential linux-headers-9.9.9-test dkms libc6:i386" "$t/out" &&
	[ "$(sed -n 1,3p "$ev" | tr "\n" "|")" = "dpkg --add-architecture i386|apt-get update|apt-get install -y python3 build-essential linux-headers-9.9.9-test dkms libc6:i386|" ] &&
	grep -q "^installer" "$ev"'

# n to the packages: nothing is installed, nothing else changes, exit 1
fresh
nodrv
mkdisc 999.1
rm -rf "$t/pre"
printf '\nn\n' | env -u GS_DRIVER_VERSION GS_PKG=apt sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc=$?
check "n to the prerequisites: nothing is installed or changed, exit 1" \
	'[ "$rc" = 1 ] && ! grep -q "^apt-get\|^installer" "$ev" && [ ! -e "$conf" ] && grep -q "Install them yourself" "$t/out"'

# dnf, zypper, pacman: the package names of each family (--yes)
for pm in dnf zypper pacman; do
	fresh
	nodrv
	mkdisc 999.1
	rm -rf "$t/pre" "$t/mod" "$t/libc32" "$t/rpm-elfutils"
	case $pm in
	dnf) k=6.9.0-100.fc40.x86_64; want="dnf install -y python3 gcc make kernel-devel-$k dkms glibc.i686 elfutils-libelf-devel" ;;
	zypper) k=6.4.0-150600.23-default; want="zypper -n install python3 gcc make kernel-default-devel dkms glibc-32bit" ;;
	pacman) k=6.6.30-1-lts; want="pacman -S --needed --noconfirm python base-devel linux-lts-headers dkms lib32-glibc" ;;
	esac
	env -u GS_DRIVER_VERSION GS_PKG=$pm GS_KERNEL=$k sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
	check "$pm: the prerequisites are the family's packages" '[ "$(head -n1 "$ev")" = "$want" ] && grep -q "^installer" "$ev"'
done

# headers still missing after the install (the repository has a newer kernel's only): stop, say to update and restart
fresh
nodrv
mkdisc 999.1
rm -rf "$t/mod"
: >"$t/noheaders"
env -u GS_DRIVER_VERSION GS_PKG=dnf GS_KERNEL=9.9.9-old sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "headers of the running kernel still missing: stop with update-and-restart, no installer" \
	'[ "$rc" = 1 ] && grep -q "Update the system, restart the VM into the new kernel" "$t/out" && ! grep -q "^installer" "$ev"'

# no known package manager: the list and a plain stop
fresh
nodrv
mkdisc 999.1
rm -rf "$t/pre"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "no apt, dnf, zypper or pacman: the missing tools are named and nothing changes" \
	'[ "$rc" = 1 ] && grep -q "install them with your package manager" "$t/out" && ! grep -q "^installer" "$ev"'

# ---- multi-kernel headers for staged /boot/vmlinuz-* kernels (UX Gap (b))

# apt: running kernel + newly staged kernel in GS_BOOT_DIR; ignores *.old, *rescue*, *.bak, non-version symlinks, and deduplicates
fresh
nodrv
mkdisc 999.1
rm -rf "$t/pre" "$t/mod" "$t/libc32"
: >"$t/boot/vmlinuz-6.1.0-30-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-32-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-29-cloud-amd64.old"
: >"$t/boot/vmlinuz-0-rescue-abcdef012345"
: >"$t/boot/vmlinuz-6.1.0-28-cloud-amd64.bak"
: >"$t/boot/vmlinuz-linux"
: >"$t/boot/custom-image"
ln -s vmlinuz-6.1.0-32-cloud-amd64 "$t/boot/vmlinuz-current"
ln -s custom-image "$t/boot/vmlinuz-badlink"
ln -s nonexistent-target "$t/boot/vmlinuz-dangling"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.1.0-30-cloud-amd64 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "apt multi-kernel: installs headers for both running and staged kernels, skips old/rescue/bak/bad symlinks without duplicates" \
	'[ "$rc" = 0 ] &&
	grep -q "Missing: python3, a C compiler and make, the headers of the running kernel 6.1.0-30-cloud-amd64, the headers of staged kernel 6.1.0-32-cloud-amd64, dkms, the 32-bit C library" "$t/out" &&
	grep -qx "apt-get install -y python3 build-essential linux-headers-6.1.0-30-cloud-amd64 linux-headers-6.1.0-32-cloud-amd64 dkms libc6:i386" "$ev" &&
	[ -f "$t/mod/6.1.0-30-cloud-amd64/build/Makefile" ] && [ -f "$t/mod/6.1.0-32-cloud-amd64/build/Makefile" ] &&
	grep -q "^installer" "$ev"'

# apt: running kernel already has headers, only staged kernel is missing headers
fresh
nodrv
mkdisc 999.1
mkdir -p "$t/mod/6.1.0-30-cloud-amd64/build"
: >"$t/mod/6.1.0-30-cloud-amd64/build/Makefile"
: >"$t/boot/vmlinuz-6.1.0-30-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-32-cloud-amd64"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.1.0-30-cloud-amd64 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "apt multi-kernel: installs only staged kernel headers when running kernel headers are already present" \
	'[ "$rc" = 0 ] && grep -qx "apt-get install -y linux-headers-6.1.0-32-cloud-amd64" "$ev" &&
	[ -f "$t/mod/6.1.0-32-cloud-amd64/build/Makefile" ] && grep -q "^installer" "$ev"'

# apt: unavailable custom staged kernel header package warns cleanly without failing the running kernel's install
fresh
nodrv
mkdisc 999.1
rm -rf "$t/mod"
: >"$t/boot/vmlinuz-6.1.0-30-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-32-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-99-custom"
printf 'linux-headers-6.1.0-99-custom\n' >"$t/apt-missing"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.1.0-30-cloud-amd64 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "apt multi-kernel: unavailable staged kernel header warns cleanly and installs running + available staged headers" \
	'[ "$rc" = 0 ] &&
	grep -q "Warning: staged kernel header package linux-headers-6.1.0-99-custom is not available in apt cache; skipping it." "$t/out" &&
	grep -qx "apt-get install -y linux-headers-6.1.0-30-cloud-amd64 linux-headers-6.1.0-32-cloud-amd64" "$ev" &&
	[ -f "$t/mod/6.1.0-30-cloud-amd64/build/Makefile" ] && [ -f "$t/mod/6.1.0-32-cloud-amd64/build/Makefile" ] &&
	grep -q "^installer" "$ev"'

# apt: running kernel headers missing after install while staged kernel headers succeed still exits 1 with existing guidance
fresh
nodrv
mkdisc 999.1
rm -rf "$t/mod"
: >"$t/noheaders"
: >"$t/boot/vmlinuz-6.1.0-30-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-32-cloud-amd64"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.1.0-30-cloud-amd64 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "apt multi-kernel: missing running kernel headers still exits 1 even when staged headers succeed" \
	'[ "$rc" = 1 ] && [ -f "$t/mod/6.1.0-32-cloud-amd64/build/Makefile" ] &&
	grep -q "The headers of the running kernel 6.1.0-30-cloud-amd64 are still not installed" "$t/out" &&
	grep -q "Update the system, restart the VM into the new kernel" "$t/out" && ! grep -q "^installer" "$ev"'

# dnf: running + staged kernel both request kernel-devel-<kv>, rescue skipped
fresh
nodrv
mkdisc 999.1
rm -rf "$t/mod"
: >"$t/boot/vmlinuz-6.9.0-100.fc40.x86_64"
: >"$t/boot/vmlinuz-6.9.0-200.fc40.x86_64"
: >"$t/boot/vmlinuz-0-rescue-123456"
env -u GS_DRIVER_VERSION GS_PKG=dnf GS_KERNEL=6.9.0-100.fc40.x86_64 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "dnf multi-kernel: requests kernel-devel for both running and staged kernels" \
	'[ "$rc" = 0 ] && grep -qx "dnf install -y kernel-devel-6.9.0-100.fc40.x86_64 kernel-devel-6.9.0-200.fc40.x86_64" "$ev" &&
	grep -q "^installer" "$ev"'

# zypper: deduplicates identical flavor package across two kernels while adding a distinct flavor
fresh
nodrv
mkdisc 999.1
rm -rf "$t/mod"
: >"$t/boot/vmlinuz-6.4.0-150600.23-default"
: >"$t/boot/vmlinuz-6.4.0-150600.25-default"
: >"$t/boot/vmlinuz-6.4.0-150600.25-rt"
env -u GS_DRIVER_VERSION GS_PKG=zypper GS_KERNEL=6.4.0-150600.23-default sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "zypper multi-kernel: deduplicates flavor header packages across staged kernels" \
	'[ "$rc" = 0 ] && grep -qx "zypper -n install kernel-default-devel kernel-rt-devel" "$ev" &&
	grep -q "^installer" "$ev"'

# ---- staged-kernel DKMS autoinstall after NVIDIA's .run installer

# staged kernel with headers installed gets dkms autoinstall AFTER the installer (and before update-initramfs);
# running kernel ($kver) and a staged kernel missing $moddir/$kv/build/Makefile are skipped
fresh
nodrv
mkdisc 999.1
rm -rf "$t/mod"
mkdir -p "$t/usrsrc/nvidia-999.1"
printf '#!/bin/sh\n' >"$t/usrsrc/nvidia-999.1/pahole.sh"
chmod 0644 "$t/usrsrc/nvidia-999.1/pahole.sh"
: >"$t/boot/vmlinuz-6.1.0-30-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-32-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-99-custom"
printf 'linux-headers-6.1.0-99-custom\n' >"$t/apt-missing"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.1.0-30-cloud-amd64 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "staged kernel DKMS: runs dkms autoinstall for staged kernel after installer, skips running kernel and missing headers" \
	'[ "$rc" = 0 ] &&
	grep -qx "dkms autoinstall -k 6.1.0-32-cloud-amd64" "$ev" &&
	! grep -q "dkms autoinstall -k 6.1.0-30-cloud-amd64" "$ev" &&
	! grep -q "dkms autoinstall -k 6.1.0-99-custom" "$ev" &&
	[ "$(grep -n "^installer NVIDIA-Linux-x86_64-999.1-grid.run" "$ev" | cut -d: -f1)" -lt "$(grep -n "^dkms autoinstall -k 6.1.0-32-cloud-amd64$" "$ev" | cut -d: -f1)" ] &&
	[ "$(grep -n "^dkms autoinstall -k 6.1.0-32-cloud-amd64$" "$ev" | cut -d: -f1)" -lt "$(grep -n "^update-initramfs -u -k all$" "$ev" | cut -d: -f1)" ] &&
	[ "$(stat -c %a "$t/usrsrc/nvidia-999.1/pahole.sh")" = 755 ] &&
	grep -q "Building DKMS modules for staged kernel 6.1.0-32-cloud-amd64: dkms autoinstall -k 6.1.0-32-cloud-amd64" "$t/out" &&
	grep -q "DKMS modules built for staged kernel 6.1.0-32-cloud-amd64" "$t/out"'

# second run (driver already installed, action=patch): does not re-run dkms autoinstall for staged kernels
: >"$ev"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.1.0-30-cloud-amd64 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "staged kernel DKMS: second run (already installed) does not re-run dkms autoinstall" \
	'[ "$rc" = 0 ] && ! grep -q "^dkms " "$ev"'

# replace path (--existing=replace): runs dkms autoinstall for staged kernel after installer
: >"$ev"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.1.0-30-cloud-amd64 sh "$t/tools/linux/install.sh" --yes --existing=replace </dev/null >"$t/out" 2>&1
rc=$?
check "staged kernel DKMS: --existing=replace also runs dkms autoinstall for staged kernel after installer" \
	'[ "$rc" = 0 ] &&
	grep -qx "dkms autoinstall -k 6.1.0-32-cloud-amd64" "$ev" &&
	[ "$(grep -n "^installer NVIDIA-Linux-x86_64-999.1-grid.run" "$ev" | cut -d: -f1)" -lt "$(grep -n "^dkms autoinstall -k 6.1.0-32-cloud-amd64$" "$ev" | cut -d: -f1)" ]'

# failed dkms autoinstall for a staged kernel: non-fatal warning with sudo dkms autoinstall guidance, running kernel install succeeds
fresh
nodrv
mkdisc 999.1
mkdir -p "$t/mod/6.1.0-30-cloud-amd64/build" "$t/mod/6.1.0-32-cloud-amd64/build"
: >"$t/mod/6.1.0-30-cloud-amd64/build/Makefile"
: >"$t/mod/6.1.0-32-cloud-amd64/build/Makefile"
: >"$t/boot/vmlinuz-6.1.0-30-cloud-amd64"
: >"$t/boot/vmlinuz-6.1.0-32-cloud-amd64"
env -u GS_DRIVER_VERSION GS_KERNEL=6.1.0-30-cloud-amd64 GS_TEST_DKMS_RC=1 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "staged kernel DKMS: failed dkms autoinstall warns cleanly without aborting the running kernel install" \
	'[ "$rc" = 0 ] &&
	grep -qx "dkms autoinstall -k 6.1.0-32-cloud-amd64" "$ev" &&
	grep -q "Warning: dkms autoinstall -k 6.1.0-32-cloud-amd64 failed; after rebooting into 6.1.0-32-cloud-amd64, run .sudo dkms autoinstall." "$t/out" &&
	[ -f "$conf" ] && patched "$t/nvidia-gridd"'

# ---- the desktop

# running: stopped after one confirmation, NVIDIA's installer runs, then it is started again
fresh
nodrv
mkdisc 999.1
: >"$t/dm"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
check "a running desktop is stopped for NVIDIA's installer and started again" \
	'[ "$(grep "display-manager\|^installer" "$ev" | tr "\n" "|")" = "systemctl is-active --quiet display-manager.service|systemctl stop display-manager.service|installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary --dkms|systemctl start display-manager.service|" ]'

# n to stopping it, or this terminal inside the desktop: nothing changes
fresh
nodrv
mkdisc 999.1
: >"$t/dm"
printf '\nn\n' | env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" >"$t/out" 2>&1
rc1=$?
env -u GS_DRIVER_VERSION GS_SESSION_TYPE=x11 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out2" 2>&1
rc2=$?
check "n to stopping the desktop, or a terminal inside it: nothing changes" \
	'[ "$rc1" = 1 ] && [ "$rc2" = 1 ] && ! grep -q "^installer\|stop display-manager" "$ev" && grep -q "Switch to a text console" "$t/out2"'

# ---- uninstall

# interactive: n keeps the driver, n keeps the files, y removes the setting
fresh
inst --yes </dev/null
printf 'n\nn\ny\n' | sh "$t/tools/linux/uninstall.sh" >"$t/out" 2>&1
check "uninstall: each answer is followed (driver kept, files kept, setting removed)" \
	'patched "$t/libcuda.so.999.1" && [ ! -e "$conf" ] && ! grep -q "^nvidia-uninstall" "$ev" && grep -q "Remove NVIDIA.s guest driver too? \[Y/n\]" "$t/out"'

# --yes: the originals go back before NVIDIA's uninstaller runs, then the setting and the driver are removed
fresh
inst --yes </dev/null
uninst --yes </dev/null
rc=$?
check "uninstall --yes puts the originals back, removes the setting and then the driver" \
	'[ "$rc" = 0 ] && [ "$(sum "$t/nvidia-gridd")" = "$og" ] && [ ! -e "$conf" ] && grep -qx "nvidia-uninstall --silent gridd=gridd" "$ev" &&
	[ ! -e "$state/999.1" ] && grep -q "Restart the VM" "$t/out"'

# --yes --keep-driver: our changes go, NVIDIA's driver stays
fresh
inst --yes </dev/null
uninst --yes --keep-driver </dev/null
check "uninstall --yes --keep-driver keeps NVIDIA's driver" \
	'[ "$(sum "$t/nvidia-gridd")" = "$og" ] && [ ! -e "$conf" ] && ! grep -q "^nvidia-uninstall" "$ev"'

# a driver from a package is removed with the package manager
fresh
inst --yes </dev/null
: >"$t/pkgdrv"
GS_PKG=apt uninst --yes </dev/null
check "uninstall removes a driver from a package with the package manager" 'grep -qx "apt-get remove -y nvidia-linux-grid-580" "$ev" && ! grep -q "^nvidia-uninstall" "$ev"'

# driver files that cannot be checked: reported, exit 1, and the driver is not removed
fresh
inst --yes </dev/null
mkdir -p "$t/tools2/linux"
cp "$src/install.sh" "$src/uninstall.sh" "$src/driver-file.sh" "$t/tools2/linux/"
printf 'echo "driver-files: no version" >&2\nexit 2\n' >"$t/tools2/linux/driver-files.sh"
sh "$t/tools2/linux/uninstall.sh" --yes >"$t/out" 2>&1
rc=$?
check "uninstall reports driver files that could not be checked and keeps the driver" \
	'[ "$rc" = 1 ] && grep -q "driver files (they could not be checked)" "$t/out" && grep -q "driver-files: no version" "$t/out" && ! grep -q "^nvidia-uninstall" "$ev"'

# ---- GPU generation scoping (Ampere-only zero-patch, Ada-only, Blackwell, mixed, no-PCI fallback, --force-patch)

mkpci() {   # mkpci <dir> <slot> <vendor> <device> [class]
	mkdir -p "$1/$2"
	printf '%s\n' "$3" >"$1/$2/vendor"
	printf '%s\n' "$4" >"$1/$2/device"
	[ -n "${5:-}" ] && printf '%s\n' "$5" >"$1/$2/class"
}

# Ampere-only guest via sysfs: skips modprobe setting and driver file patching, keeps pahole.sh chmod +x
fresh
rm -rf "$t/pci"
mkpci "$t/pci" 0000:01:00.0 0x10de 0x2204 0x030000
mkdir -p "$t/usrsrc/nvidia-999.1"
printf '#!/bin/sh\n' >"$t/usrsrc/nvidia-999.1/pahole.sh"
chmod 0644 "$t/usrsrc/nvidia-999.1/pahole.sh"
GS_PCI_DEVICES_DIR=$t/pci inst --yes </dev/null
rc=$?
check "Ampere-only guest (sysfs): skips modprobe and driver files, keeps pahole.sh" \
	'[ "$rc" = 0 ] && [ ! -e "$conf" ] && ! grep -q update-initramfs "$ev" && [ "$(sum "$t/nvidia-gridd")" = "$og" ] &&
	! patched "$t/libcuda.so.999.1" && [ "$(stat -c %a "$t/usrsrc/nvidia-999.1/pahole.sh")" = 755 ] &&
	grep -q "Ampere-only NVIDIA GPU detected" "$t/out" && grep -q "stock guest driver needs no guest patches" "$t/out"'

# Ampere-only guest via GS_PCI_IDS (multiple GA10x + GA100): skips modprobe and binary patching
fresh
GS_PCI_IDS="0x2204,0x25b6 0x20b2" inst --yes </dev/null
rc=$?
check "Ampere-only guest (GS_PCI_IDS, GA10x + GA100): skips modprobe and driver files" \
	'[ "$rc" = 0 ] && [ ! -e "$conf" ] && ! grep -q update-initramfs "$ev" && [ "$(sum "$t/nvidia-gridd")" = "$og" ] &&
	! patched "$t/libcuda.so.999.1" && grep -q "Ampere-only NVIDIA GPU detected" "$t/out"'

# Ampere-only fresh install from disc: installs driver with proprietary kernel module and pahole.sh, skips modprobe and file patches
fresh
nodrv
mkdisc 999.1
mkdir -p "$t/usrsrc/nvidia-999.1"
printf '#!/bin/sh\n' >"$t/usrsrc/nvidia-999.1/pahole.sh"
chmod 0644 "$t/usrsrc/nvidia-999.1/pahole.sh"
env -u GS_DRIVER_VERSION GS_PCI_IDS=0x2204 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "Ampere-only fresh install: installs proprietary driver and pahole.sh, skips modprobe and driver files" \
	'[ "$rc" = 0 ] && grep -qx "installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary --dkms" "$ev" &&
	[ "$(stat -c %a "$t/usrsrc/nvidia-999.1/pahole.sh")" = 755 ] && [ ! -e "$conf" ] && ! grep -q update-initramfs "$ev" &&
	[ "$(sum "$t/nvidia-gridd")" = "$og" ] && ! patched "$t/libcuda.so.999.1"'

# Ada-only guest (also ignoring an NVIDIA HDA audio function with class 0x040300): RMSetVgpuGspPluginOffloadMode=0 only + driver files
fresh
rm -rf "$t/pci"
mkpci "$t/pci" 0000:01:00.0 0x10de 0x26b1 0x030200
mkpci "$t/pci" 0000:01:00.1 0x10de 0x22ba 0x040300
GS_PCI_DEVICES_DIR=$t/pci inst --yes </dev/null
rc=$?
GS_PCI_DEVICES_DIR=$t/pci inst --yes </dev/null
check "Ada-only guest: writes RMSetVgpuGspPluginOffloadMode=0 only (omits Rm4598628) and patches driver files" \
	'[ "$rc" = 0 ] && grep -qxF "options nvidia NVreg_RegistryDwords=\"RMSetVgpuGspPluginOffloadMode=0\"" "$conf" &&
	! grep -q "Rm4598628" "$conf" && patched "$t/nvidia-gridd" && patched "$t/libcuda.so.999.1" && [ "$(grep -c update-initramfs "$ev")" = 1 ]'

# Blackwell guest (2900..2fff): writes both RMSetVgpuGspPluginOffloadMode=0 and Rm4598628 + driver files
fresh
GS_PCI_IDS="0x2bb5" inst --yes </dev/null
rc=$?
check "Blackwell guest: writes RMSetVgpuGspPluginOffloadMode=0 and Rm4598628 and patches driver files" \
	'[ "$rc" = 0 ] && grep -qxF "options nvidia NVreg_RegistryDwords=\"RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6\"" "$conf" &&
	patched "$t/nvidia-gridd" && patched "$t/libcuda.so.999.1"'

# Mixed Ampere + Blackwell guest: writes both dwords and patches driver files
fresh
GS_PCI_IDS="0x2204,0x2bb5" inst --yes </dev/null
rc=$?
check "Mixed Ampere + Blackwell guest: writes both dwords and patches driver files" \
	'[ "$rc" = 0 ] && grep -qxF "options nvidia NVreg_RegistryDwords=\"RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6\"" "$conf" &&
	patched "$t/nvidia-gridd" && patched "$t/libcuda.so.999.1"'

# No NVIDIA PCI device detected (pre-attach template image via empty GS_PCI_IDS): safe fallback writes both dwords + driver files
fresh
GS_PCI_IDS="" inst --yes </dev/null
rc=$?
check "No NVIDIA PCI device detected (template fallback): writes both dwords and patches driver files" \
	'[ "$rc" = 0 ] && grep -qxF "options nvidia NVreg_RegistryDwords=\"RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6\"" "$conf" &&
	patched "$t/nvidia-gridd" && patched "$t/libcuda.so.999.1"'

# --force-patch overrides Ampere-only skip and Ada-only Rm4598628 omission
fresh
GS_PCI_IDS="0x2204" inst --yes --force-patch </dev/null
rc=$?
check "--force-patch on Ampere-only guest: writes both dwords and patches driver files" \
	'[ "$rc" = 0 ] && grep -qxF "options nvidia NVreg_RegistryDwords=\"RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6\"" "$conf" &&
	patched "$t/nvidia-gridd" && patched "$t/libcuda.so.999.1"'

fresh
GS_PCI_IDS="0x26b1" inst --yes --force-patch </dev/null
rc=$?
check "--force-patch on Ada-only guest: writes both dwords and patches driver files" \
	'[ "$rc" = 0 ] && grep -qxF "options nvidia NVreg_RegistryDwords=\"RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6\"" "$conf" &&
	patched "$t/nvidia-gridd" && patched "$t/libcuda.so.999.1"'

sh "$t/tools/linux/install.sh" --uninstall --force-patch </dev/null >/dev/null 2>&1
rc=$?
check "--force-patch with --uninstall is a usage error" '[ "$rc" = 2 ]'

# ---- v0.6.3 multi-distro hardening: Ubuntu drm_display_helper/linux-modules-extra, Arch [multilib], openSUSE dkms, --dkms, dracut, Fedora elfutils, UEFI Secure Boot

# Ubuntu/apt: missing drm_display_helper installs linux-modules-extra-$kver (and staged kernel's when available)
fresh
nodrv
mkdisc 999.1
: >"$t/nodrm"
: >"$t/boot/vmlinuz-6.8.0-45-generic"
: >"$t/boot/vmlinuz-6.8.0-48-generic"
mkdir -p "$t/mod/6.8.0-45-generic/build" "$t/mod/6.8.0-48-generic/build"
: >"$t/mod/6.8.0-45-generic/build/Makefile"
: >"$t/mod/6.8.0-48-generic/build/Makefile"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.8.0-45-generic sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "apt: missing drm_display_helper installs linux-modules-extra for running and staged kernels" \
	'[ "$rc" = 0 ] && grep -qx "apt-get install -y linux-modules-extra-6.8.0-45-generic linux-modules-extra-6.8.0-48-generic" "$ev" && grep -q "^installer" "$ev"'

# has_drm_display_helper satisfied by /boot/config-$kv (CONFIG_DRM_DISPLAY_HELPER=y) or modules.builtin: does NOT request linux-modules-extra
fresh
nodrv
mkdisc 999.1
: >"$t/nodrm"
printf 'CONFIG_DRM_DISPLAY_HELPER=y\n' >"$t/boot/config-9.9.9-test"
env -u GS_DRIVER_VERSION GS_PKG=apt sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "apt: CONFIG_DRM_DISPLAY_HELPER=y in /boot/config satisfies drm_display_helper without linux-modules-extra" \
	'[ "$rc" = 0 ] && ! grep -q "linux-modules-extra" "$ev" && grep -q "^installer" "$ev"'

fresh
nodrv
mkdisc 999.1
: >"$t/nodrm"
printf 'kernel/drivers/gpu/drm/display/drm_display_helper.ko\n' >"$t/mod/9.9.9-test/modules.builtin"
env -u GS_DRIVER_VERSION GS_PKG=apt sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "apt: modules.builtin entry satisfies drm_display_helper without linux-modules-extra" \
	'[ "$rc" = 0 ] && ! grep -q "linux-modules-extra" "$ev" && grep -q "^installer" "$ev"'

# Ubuntu linux-kvm: missing drm_display_helper and linux-modules-extra-$kver unavailable -> actionable linux-generic + reboot hint
fresh
nodrv
mkdisc 999.1
: >"$t/nodrm"
mkdir -p "$t/mod/6.8.0-45-kvm/build"
: >"$t/mod/6.8.0-45-kvm/build/Makefile"
printf 'linux-modules-extra-6.8.0-45-kvm\n' >"$t/apt-missing"
env -u GS_DRIVER_VERSION GS_PKG=apt GS_KERNEL=6.8.0-45-kvm sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "apt: linux-kvm without linux-modules-extra prints actionable linux-generic + reboot hint" \
	'[ "$rc" = 0 ] && ! grep -q "linux-modules-extra-6.8.0-45-kvm" "$ev" && grep -q "linux-generic" "$t/out" && grep -q "linux-modules-extra" "$t/out"'

# Installer failure with drm_display_helper / CONFIG_DRM in $ilog prints the linux-generic hint
fresh
nodrv
mkdisc 999.1
env -u GS_DRIVER_VERSION GS_TEST_IRC=1 GS_TEST_LOG='ERROR: modpost: "drm_dp_aux_register" [nvidia-drm.ko] undefined (drm_display_helper missing)' \
	sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "installer failure mentioning drm_display_helper prints linux-generic + reboot hint" \
	'[ "$rc" = 1 ] && grep -q "missing the drm_display_helper module" "$t/out" && grep -q "linux-generic" "$t/out"'

# Arch Linux [multilib] disabled: skips lib32-glibc cleanly, prints note, passes --no-install-compat32-libs to .run
fresh
nodrv
mkdisc 999.1
rm -rf "$t/libc32"
: >"$t/pacman-no-multilib"
env -u GS_DRIVER_VERSION GS_PKG=pacman GS_KERNEL=6.6.30-1-lts sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "Arch [multilib] disabled: skips lib32-glibc cleanly and passes --no-install-compat32-libs" \
	'[ "$rc" = 0 ] && ! grep -q "lib32-glibc" "$ev" &&
	grep -q "lib32-glibc skipped because \[multilib\] is disabled in /etc/pacman.conf" "$t/out" &&
	grep -qx "installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary --dkms --no-install-compat32-libs" "$ev"'

# openSUSE zypper missing dkms: warns clearly, skips dkms package, omits --dkms when dkms binary is absent, and continues cleanly
fresh
nodrv
mkdisc 999.1
rm -f "$t/pre/dkms"
: >"$t/zypper-no-dkms"
mkdir -p "$t/bin_nodkms"
for f in "$t/bin"/*; do
	b=$(basename "$f")
	[ "$b" = dkms ] && continue
	ln -sf "$f" "$t/bin_nodkms/$b"
done
# Strip any system dkms from PATH as well by placing only bin_nodkms + minimal standard dirs if dkms is absent, or shadowing? Wait: check if host has dkms.
PATH=$t/bin_nodkms:/usr/bin:/bin env -u GS_DRIVER_VERSION GS_PKG=zypper GS_KERNEL=6.4.0-150600.23-default sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
if command -v dkms >/dev/null 2>&1; then
	want_zyp_inst="installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary"
else
	want_zyp_inst="installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary"
fi
# If host /usr/sbin/dkms or /usr/bin/dkms exists, test --dkms omission using a PATH without host dkms directory:
if ! PATH=$t/bin_nodkms:/usr/bin:/bin command -v dkms >/dev/null 2>&1; then
	check "openSUSE zypper without dkms: warns cleanly, skips dkms package, omits --dkms, and continues" \
		'[ "$rc" = 0 ] && ! grep -q " dkms" "$ev" &&
		grep -q "dkms is unavailable in configured zypper repositories; continuing without DKMS" "$t/out" &&
		grep -qx "$want_zyp_inst" "$ev"'
else
	check "openSUSE zypper without dkms: warns cleanly, skips dkms package, and continues" \
		'[ "$rc" = 0 ] && ! grep -q " dkms" "$ev" &&
		grep -q "dkms is unavailable in configured zypper repositories; continuing without DKMS" "$t/out" &&
		grep -q "^installer NVIDIA-Linux-x86_64-999.1-grid.run --silent --kernel-module-type=proprietary" "$ev"'
fi

# Multi-kernel dracut: prefers dracut --regenerate-all --force, falls back to dracut -f if --regenerate-all fails
fresh
mkdir -p "$t/bin_dracut"
cat >"$t/bin_dracut/dracut" <<EOF
#!/bin/sh
echo "dracut \$*" >>$ev
if [ -e $t/dracut-regen-fail ] && [ "\$1" = "--regenerate-all" ]; then exit 1; fi
exit 0
EOF
chmod +x "$t/bin_dracut/dracut"
(GS_INITRAMFS_PATH=$t/bin_dracut inst --yes </dev/null)
rc1=$?
check "dracut: uses dracut --regenerate-all --force for multi-kernel initramfs" \
	'[ "$rc1" = 0 ] && grep -qx "dracut --regenerate-all --force" "$ev" && ! grep -qx "dracut -f" "$ev"'
fresh
: >"$t/dracut-regen-fail"
(GS_INITRAMFS_PATH=$t/bin_dracut inst --yes </dev/null)
rc2=$?
rm -f "$t/dracut-regen-fail"
check "dracut: falls back to dracut -f when --regenerate-all --force fails" \
	'[ "$rc2" = 0 ] && grep -qx "dracut --regenerate-all --force" "$ev" && grep -qx "dracut -f" "$ev"'

# Fedora dnf: skips elfutils-libelf-devel gracefully when dnf info reports it unavailable
fresh
nodrv
mkdisc 999.1
rm -rf "$t/pre" "$t/mod" "$t/libc32" "$t/rpm-elfutils"
: >"$t/dnf-no-elfutils"
env -u GS_DRIVER_VERSION GS_PKG=dnf GS_KERNEL=6.9.0-100.fc40.x86_64 sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "dnf: skips elfutils-libelf-devel cleanly when unavailable in repos" \
	'[ "$rc" = 0 ] && grep -qx "dnf install -y python3 gcc make kernel-devel-6.9.0-100.fc40.x86_64 dkms glibc.i686" "$ev" && grep -q "^installer" "$ev"'

# UEFI Secure Boot: efivars SecureBoot-* last byte 0x01 warns on install; 0x00 stays quiet; $ilog rejection prints MOK hint
fresh
nodrv
mkdisc 999.1
mkdir -p "$t/efivars"
printf '\006\000\000\000\000' >"$t/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "UEFI Secure Boot disabled (0x00): no Secure Boot warning" \
	'[ "$rc" = 0 ] && ! grep -q "Secure Boot" "$t/out"'

fresh
nodrv
mkdisc 999.1
mkdir -p "$t/efivars"
printf '\006\000\000\000\001' >"$t/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"
env -u GS_DRIVER_VERSION sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc=$?
check "UEFI Secure Boot enabled (0x01): prints MOK / Secure Boot note on install" \
	'[ "$rc" = 0 ] && grep -q "UEFI Secure Boot is enabled" "$t/out" && grep -q "mokutil" "$t/out"'

fresh
nodrv
mkdisc 999.1
env -u GS_DRIVER_VERSION GS_TEST_IRC=1 GS_TEST_LOG='ERROR: Unable to load the kernel module nvidia.ko: Required key not available' \
	sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out" 2>&1
rc1=$?
rm -f "$t/nvidia-installer.log"
env -u GS_DRIVER_VERSION GS_TEST_IRC=1 GS_TEST_LOG='modprobe: ERROR: could not insert nvidia: Key was rejected by service' \
	sh "$t/tools/linux/install.sh" --yes </dev/null >"$t/out2" 2>&1
rc2=$?
check "Secure Boot rejection in installer log prints MOK enrollment / Secure Boot explanation" \
	'[ "$rc1" = 1 ] && [ "$rc2" = 1 ] &&
	grep -q "UEFI Secure Boot blocked loading" "$t/out" && grep -q "mokutil" "$t/out" &&
	grep -q "UEFI Secure Boot blocked loading" "$t/out2" && grep -q "mokutil" "$t/out2"'

# nothing of ours stays: no service, timer, udev rule or startup entry is written anywhere
check "the tools write no service, timer, udev rule or startup entry" \
	'! grep -Eq "systemctl (enable|daemon-reload)|/etc/systemd|udev/rules|crontab|/etc/rc\.local|autostart" "$src/install.sh"'

[ "$fail" = 0 ] || { echo "linux install: FAILED"; exit 1; }
echo "linux install: all passed"
