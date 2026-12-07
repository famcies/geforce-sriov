#!/bin/sh
# SPDX-License-Identifier: MIT
# The one Linux guest step, as root. It runs once and leaves nothing running: no service, timer, udev rule or startup
# entry of its own.
#   sh install.sh [--yes] [--existing=patch|replace] [--force-patch]
#   sh uninstall.sh [--yes] [--keep-driver]           (= install.sh --uninstall ...)
# Install:
#  1. NVIDIA's guest driver. The source is the disc's ../nvidia/linux/NVIDIA-Linux-x86_64-<version>-grid.run when
#     ../nvidia/MANIFEST names it with a matching SHA-256; the tools look nowhere else. No driver installed: the source is
#     installed (asked; --yes installs it). A driver
#     installed: [r]eplace (default when the versions differ), [p]atch it (default when they are equal; no question
#     when it is already patched) or [s]kip; --existing chooses without a question. Replace puts the saved originals
#     back, removes the installed driver (with the package manager when a package installed it, else nvidia-uninstall)
#     and installs the source. Before NVIDIA's installer runs, missing prerequisites (C compiler, make, the headers of
#     the running and staged kernels, dkms, the 32-bit C library, python3) are installed with apt, dnf, zypper or pacman after one
#     confirmation that lists the packages, and a running desktop is stopped after one confirmation and started again
#     afterwards. NVIDIA's installer runs with --silent --kernel-module-type=proprietary (NVIDIA's open kernel module
#     cannot work with this host), plus --dkms when dkms is available and --no-install-compat32-libs when 32-bit libc is
#     unavailable (e.g. Arch without [multilib]): it registers the module with DKMS when dkms is installed and puts the 32-bit
#     libraries in the folder of the 32-bit C library. An installed open kernel module is replaced with the disc's
#     driver (the default, also with --yes); without a driver on the disc, or with patch or skip, the run stops (exit 1).
#     When NVIDIA's installer fails on a kernel header the guest kernel no longer has, the message says which kernel
#     to use. With the driver in place, the execute bit NVIDIA's installer leaves off its DKMS source's pahole.sh is set,
#     and dkms autoinstall is run for any staged kernels whose headers are installed.
#  2. Every driver file is checked against driver-rows.tsv before anything changes. A file that does not hold the code
#     of its rows (a newer build) is skipped with a warning and stays as it is; when one holds it but not as the rows
#     expect, nothing changes (all or nothing).
#  3. The driver setting (one modprobe line, then the initramfs). On an Ampere-only guest (unless --force-patch),
#     NVIDIA's stock driver needs no guest patches, so steps 3 and 4 are skipped while driver install and pahole.sh
#     still run. On an Ada-only guest (no Blackwell detected, unless --force-patch), only RMSetVgpuGspPluginOffloadMode=0
#     is written; on Blackwell, pre-attach templates with no detected NVIDIA PCI device, or --force-patch, both
#     RMSetVgpuGspPluginOffloadMode=0 and Rm4598628=0xbf5ae9c6 are written.
#  4. The driver files, one question for the set (skipped on Ampere-only unless --force-patch).
# Uninstall: removes NVIDIA's guest driver unless --keep-driver (asked without --yes), puts the saved driver files back
# and removes the setting.
# A second run changes nothing. Messages are the same with --yes, as a log.
# Exit: 0 done (also when the guest tools do not recognize the driver version and have nothing to apply), 1 failed,
# 2 usage; NVIDIA's installer's exit code when it fails.
# Test overrides: GS_MODPROBE_DIR, GS_DISC_DIR, GS_PCI_DEVICES_DIR, GS_PCI_IDS,
# GS_PKG (apt, dnf, zypper, pacman or none), GS_KERNEL, GS_BOOT_DIR, GS_MODULES_DIR, GS_PREREQ_PATH (where the build tools are
# looked up), GS_INITRAMFS_PATH (where initramfs tools are looked up), GS_SESSION_TYPE, GS_SYSMOD, GS_INSTALLER_LOG, GS_USR_SRC,
# GS_EFIVARS_DIR, and those of driver-files.sh.
set -u
PATH=$PATH:/usr/sbin:/sbin   # update-initramfs and ldconfig, also when root's PATH lacks them (Debian's su)
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
conf=${GS_MODPROBE_DIR:-/etc/modprobe.d}/nvidia-vgpu-guest.conf
disc=${GS_DISC_DIR:-$here/../nvidia}
state=${GS_STATE_DIR:-/var/lib/geforce-sriov/driver-file}
kver=${GS_KERNEL:-$(uname -r)}
bootdir=${GS_BOOT_DIR:-/boot}
moddir=${GS_MODULES_DIR:-/lib/modules}
ilog=${GS_INSTALLER_LOG:-/var/log/nvidia-installer.log}
usrsrc=${GS_USR_SRC:-/usr/src}
efivars=${GS_EFIVARS_DIR:-/sys/firmware/efi/efivars}

die() { echo "install: $1" >&2; exit "${2:-1}"; }
usage="usage: install.sh [--yes] [--existing=patch|replace] [--force-patch]   (uninstall: uninstall.sh [--yes] [--keep-driver])"
openmsg="NVIDIA's open kernel module is installed, and this host needs NVIDIA's proprietary kernel module; the driver, \
its files and the setting were not changed. Run install.sh again with --existing=replace from a disc that carries \
NVIDIA's guest driver, or remove the driver (nvidia-uninstall) and install it with: \
sh NVIDIA-Linux-x86_64-<version>-grid.run --dkms --kernel-module-type=proprietary"

un=0 all=0 yes=0 keep=0 force_patch=0 existing=''
for a in "$@"; do
	case $a in
	--uninstall) un=1 ;;
	--yes) all=1 yes=1 ;;
	--keep-driver) keep=1 ;;
	--force-patch) force_patch=1 ;;
	--existing=patch | --existing=replace) existing=${a#--existing=} ;;
	*) die "$usage" 2 ;;
	esac
done
{ [ "$un" = 1 ] && { [ -n "$existing" ] || [ "$force_patch" = 1 ]; }; } || { [ "$un" = 0 ] && [ "$keep" = 1 ]; } && die "$usage" 2

applied='' skipped='' kept='' notes='' restart=0 reload=0 rc=0
note() { printf '%s\n' "$*"; }
add() { eval "$1=\"\${$1}  - \$2
\""; }

# ask <what is lost when skipped>: y -> 0, n -> 1, a -> 0 and no more questions. End of input counts as no.
ask() {
	[ "$all" = 1 ] && return 0
	verb=Apply
	[ "$un" = 1 ] && verb=Undo
	while :; do
		printf '%s this step? [y]es / [n]o / [a]ll: ' "$verb"
		read -r ans || { echo; ans=n; }
		case $ans in
		y | Y | yes) return 0 ;;
		a | A | all) all=1; return 0 ;;
		n | N | no) note "Skipped. $1"; return 1 ;;
		*) note "Answer y, n, or a." ;;
		esac
	done
}

# yn <question>: Enter or y -> 0, anything else or end of input -> 1; --yes answers yes.
yn() {
	if [ "$yes" = 1 ]; then note "$1 [Y/n] yes (--yes)"; return 0; fi
	printf '%s [Y/n] ' "$1"
	read -r ans || { echo; ans=n; }
	case $ans in '' | y | Y | yes) return 0 ;; esac
	return 1
}

rebuild_initramfs() {   # a failed rebuild is reported (exit code 1) and the run goes on
	ip=${GS_INITRAMFS_PATH:-$PATH}
	if (PATH=$ip; command -v update-initramfs >/dev/null 2>&1); then set -- update-initramfs -u -k all
	elif (PATH=$ip; command -v dracut >/dev/null 2>&1); then
		if (PATH=$ip; dracut --regenerate-all --force); then return 0; fi
		note "'dracut --regenerate-all --force' failed; falling back to 'dracut -f'."
		set -- dracut -f
	elif (PATH=$ip; command -v mkinitcpio >/dev/null 2>&1); then set -- mkinitcpio -P
	else note "No update-initramfs, dracut or mkinitcpio found: if this guest loads nvidia from an initramfs, rebuild it yourself."; return 0
	fi
	(PATH=$ip; "$@") && return 0
	note "'$*' failed: run it again yourself before you restart the VM."
	add skipped "initramfs rebuild ('$*' failed)"
	rc=1
}

driver_files() { sh "$here/driver-files.sh" "$@"; }
installed_version() { sh "$here/driver-file.sh" version 2>/dev/null; }

# ---- PCI GPU generation detection (Ampere, Ada, Blackwell)
# Reads ${GS_PCI_DEVICES_DIR:-/sys/bus/pci/devices}/*/vendor + device (or GS_PCI_IDS override: comma/space-separated IDs).
nv_total=0 nv_ampere=0 nv_ada=0 nv_blackwell=0 nv_other=0
classify_nvidia_pci_id() {
	raw=$(printf '%s' "$1" | tr 'A-F' 'a-f' | tr -d ' \t\r\n')
	case $raw in
	*:*)
		ven=${raw%%:*}
		dev=${raw#*:}
		ven=${ven#0x}
		[ "$ven" = "10de" ] || return 0 ;;
	*)
		dev=$raw ;;
	esac
	dev=${dev#0x}
	case $dev in '' | *[!0-9a-f]*) return 0 ;; esac
	dec=$((0x$dev))
	nv_total=$((nv_total + 1))
	if { [ "$dec" -ge $((0x2200)) ] && [ "$dec" -le $((0x25ff)) ]; } || { [ "$dec" -ge $((0x20b0)) ] && [ "$dec" -le $((0x20ff)) ]; }; then
		nv_ampere=$((nv_ampere + 1))
	elif [ "$dec" -ge $((0x2600)) ] && [ "$dec" -le $((0x28ff)) ]; then
		nv_ada=$((nv_ada + 1))
	elif [ "$dec" -ge $((0x2900)) ] && [ "$dec" -le $((0x2fff)) ]; then
		nv_blackwell=$((nv_blackwell + 1))
	else
		nv_other=$((nv_other + 1))
	fi
}

detect_nvidia_generations() {
	nv_total=0 nv_ampere=0 nv_ada=0 nv_blackwell=0 nv_other=0
	if [ "${GS_PCI_IDS+set}" ]; then
		while IFS= read -r id; do
			[ -n "$id" ] || continue
			classify_nvidia_pci_id "$id"
		done <<EOF
$(printf '%s\n' "$GS_PCI_IDS" | tr ',' ' ' | awk '{ for (i = 1; i <= NF; i++) print $i }')
EOF
		return 0
	fi
	pcidir=${GS_PCI_DEVICES_DIR:-/sys/bus/pci/devices}
	[ -d "$pcidir" ] || return 0
	for d in "$pcidir"/*; do
		[ -r "$d/vendor" ] && [ -r "$d/device" ] || continue
		ven=$(tr 'A-F' 'a-f' <"$d/vendor" 2>/dev/null | tr -d ' \t\r\n')
		ven=${ven#0x}
		[ "$ven" = "10de" ] || continue
		if [ -r "$d/class" ]; then
			cls=$(tr 'A-F' 'a-f' <"$d/class" 2>/dev/null | tr -d ' \t\r\n')
			case $cls in 0x03*) ;; *) continue ;; esac
		fi
		dev=$(cat -- "$d/device" 2>/dev/null)
		classify_nvidia_pci_id "$dev"
	done
}

# ---- where NVIDIA's installer comes from: this disc only

# disc_driver: sets src and srcver to the disc's Linux driver when ../nvidia/MANIFEST names it and its SHA-256 matches.
disc_driver() {
	[ -r "$disc/MANIFEST" ] || return 0
	line=$(awk -F'\t' '$1 == "linux" { print $2 "\t" $3; exit }' "$disc/MANIFEST")
	[ -n "$line" ] || return 0
	v=${line%%	*} s=${line#*	}
	f=$disc/linux/NVIDIA-Linux-x86_64-$v-grid.run
	[ -f "$f" ] || { note "$disc/MANIFEST names $f, which is not on the disc."; return 0; }
	[ "$(sha256sum -- "$f" | cut -d' ' -f1)" = "$s" ] ||
		{ note "$f does not match the SHA-256 in $disc/MANIFEST; it is not used."; return 0; }
	src=$f srcver=$v
}

# ---- the package manager: prerequisites and a driver that a package installed

pkg_family() {
	if [ -n "${GS_PKG:-}" ]; then printf '%s\n' "$GS_PKG"; return; fi
	for m in apt-get:apt dnf:dnf zypper:zypper pacman:pacman; do
		command -v "${m%%:*}" >/dev/null 2>&1 && { printf '%s\n' "${m#*:}"; return; }
	done
	echo none
}

have() { (PATH=${GS_PREREQ_PATH:-$PATH}; command -v "$1") >/dev/null 2>&1; }
has_libc32() { ldconfig -p 2>/dev/null | awk '$1 == "libc.so.6" && $2 == "(libc6)" { f = 1 } END { exit !f }'; }

has_drm_display_helper() {
	_kv=$1
	if command -v modinfo >/dev/null 2>&1 && modinfo -k "$_kv" drm_display_helper >/dev/null 2>&1; then
		return 0
	fi
	if [ -r "$bootdir/config-$_kv" ] && grep -qx 'CONFIG_DRM_DISPLAY_HELPER=y' "$bootdir/config-$_kv" 2>/dev/null; then
		return 0
	fi
	if [ -r "$moddir/$_kv/modules.builtin" ] && grep -q 'drm_display_helper' "$moddir/$_kv/modules.builtin" 2>/dev/null; then
		return 0
	fi
	return 1
}

drm_missing_hint() {
	note "Warning: kernel $kver is missing the drm_display_helper module (common on minimal or cloud kernels such as linux-kvm)."
	note "Install a full kernel such as 'linux-generic' (with its 'linux-modules-extra' package), reboot into it, and run install.sh again."
}

secure_boot_enabled() {
	[ -d "$efivars" ] || return 1
	for _sb in "$efivars"/SecureBoot-*; do
		[ -r "$_sb" ] || continue
		_byte=$(tail -c 1 -- "$_sb" 2>/dev/null | od -An -tx1 2>/dev/null | tr -d ' \t\r\n')
		[ "$_byte" = "01" ] && return 0
	done
	return 1
}

secure_boot_hint() {
	note "UEFI Secure Boot blocked loading the unsigned NVIDIA kernel module (Required key not available / Key was rejected by service)."
	note "Either disable Secure Boot in the VM's OVMF/UEFI firmware settings, or sign the module and enroll a Machine Owner Key (MOK) with mokutil (for example /var/lib/dkms/mok.pub), then reboot and run install.sh again."
}

# target_kernels: deduplicated kernel versions to ensure headers for: running kernel ($kver) first,
# followed by staged kernels found under ${GS_BOOT_DIR:-/boot}/vmlinuz-*.
target_kernels() {
	{
		printf '%s\n' "$kver"
		if [ -d "$bootdir" ]; then
			for img in "$bootdir"/vmlinuz-*; do
				[ -e "$img" ] || continue
				bname=$(basename -- "$img")
				case $bname in *.old | *rescue* | *.bak) continue ;; esac
				if [ -L "$img" ]; then
					target=$(readlink -f -- "$img" 2>/dev/null) || continue
					[ -f "$target" ] || continue
					bname=$(basename -- "$target")
					case $bname in vmlinuz-*) ;; *) continue ;; esac
					case $bname in *.old | *rescue* | *.bak) continue ;; esac
				elif [ ! -f "$img" ]; then
					continue
				fi
				kv=${bname#vmlinuz-}
				case $kv in
				'' | *[!A-Za-z0-9._+-]*) continue ;;
				[0-9]*.*) printf '%s\n' "$kv" ;;
				esac
			done
		fi
	} | awk 'NF && !seen[$0]++'
}

# build_staged_dkms: after NVIDIA's installer registers its DKMS module for the running kernel ($kver),
# build DKMS modules for any staged kernels whose headers are installed.
build_staged_dkms() {
	command -v dkms >/dev/null 2>&1 || return 0
	for kv in $(target_kernels); do
		[ "$kv" = "$kver" ] && continue
		[ -f "$moddir/$kv/build/Makefile" ] || continue
		note "Building DKMS modules for staged kernel $kv: dkms autoinstall -k $kv"
		if dkms autoinstall -k "$kv"; then
			add applied "DKMS modules built for staged kernel $kv"
		else
			note "Warning: dkms autoinstall -k $kv failed; after rebooting into $kv, run 'sudo dkms autoinstall'."
			add notes "DKMS build for staged kernel $kv failed: after rebooting into $kv, run 'sudo dkms autoinstall'"
		fi
	done
	return 0
}

kernel_header_pkg() {
	case $fam in
	apt) printf 'linux-headers-%s\n' "$1" ;;
	dnf) printf 'kernel-devel-%s\n' "$1" ;;
	zypper) printf 'kernel-%s-devel\n' "${1##*-}" ;;   # the kernel flavour: 6.4.0-150600.23-default -> kernel-default-devel
	pacman) printf '%s-headers\n' "$(pacman -Qoq -- "$moddir/$1/vmlinuz" 2>/dev/null || echo linux)" ;;
	*) printf '%s\n' - ;;
	esac
}

apt_pkg_available() {
	command -v apt-cache >/dev/null 2>&1 || return 0
	cand=$(LC_ALL=C apt-cache policy -- "$1" 2>/dev/null | awk '/^[[:space:]]*Candidate:/ { print $2; exit }')
	[ -n "$cand" ] && [ "$cand" != "(none)" ]
}

no_compat32=0 multilib_noted=0 zypper_no_dkms=0 zypper_dkms_noted=0 drm_unavail=0 drm_unavail_noted=0

# missing_prereqs <driver>: sets miss (what is missing, for people) and pkgs (the packages of $fam that provide it),
# plus req_miss/staged_miss/opt_miss and req_pkgs/staged_pkgs separating running-kernel/required items from extra staged kernels.
# python3 always (the driver file step needs it); with <driver> 1 also what NVIDIA's installer needs.
missing_prereqs() {
	miss='' req_miss='' staged_miss='' opt_miss='' pkgs='' req_pkgs='' staged_pkgs='' i386=0
	no_compat32=0 zypper_no_dkms=0 drm_unavail=0
	add_pkg() {
		# shellcheck disable=SC2086
		for _p in $1; do
			case " $pkgs " in *" $_p "*) ;; *) pkgs="$pkgs $_p" ;; esac
		done
	}
	need() {
		miss="$miss${miss:+, }$1"
		req_miss="$req_miss${req_miss:+, }$1"
		add_pkg "$2"
		# shellcheck disable=SC2086
		for _p in $2; do
			case " $req_pkgs " in *" $_p "*) ;; *) req_pkgs="$req_pkgs $_p" ;; esac
		done
	}
	need_staged() {
		miss="$miss${miss:+, }$1"
		staged_miss="$staged_miss${staged_miss:+, }$1"
		add_pkg "$2"
		# shellcheck disable=SC2086
		for _p in $2; do
			case " $req_pkgs $staged_pkgs " in *" $_p "*) ;; *) staged_pkgs="$staged_pkgs $_p" ;; esac
		done
	}
	need_opt() {
		miss="$miss${miss:+, }$1"
		opt_miss="$opt_miss${opt_miss:+, }$1"
		add_pkg "$2"
	}
	if ! have python3; then
		case $fam in pacman) need python3 python ;; *) need python3 python3 ;; esac
	fi
	[ "$1" = 1 ] || return 0
	if ! have cc && ! have gcc || ! have make; then
		case $fam in apt) need "a C compiler and make" build-essential ;; pacman) need "a C compiler and make" base-devel ;;
		*) need "a C compiler and make" "gcc make" ;; esac
	fi
	for kv in $(target_kernels); do
		[ -f "$moddir/$kv/build/Makefile" ] && continue
		h=$(kernel_header_pkg "$kv")
		if [ "$kv" = "$kver" ]; then
			need "the headers of the running kernel $kv" "$h"
		else
			need_staged "the headers of staged kernel $kv" "$h"
		fi
	done
	if [ "$fam" = apt ]; then
		for kv in $(target_kernels); do
			has_drm_display_helper "$kv" && continue
			if apt_pkg_available "linux-modules-extra-$kv"; then
				if [ "$kv" = "$kver" ]; then
					need "the DRM display helper modules of the running kernel $kv" "linux-modules-extra-$kv"
				else
					need_staged "the DRM display helper modules of staged kernel $kv" "linux-modules-extra-$kv"
				fi
			elif [ "$kv" = "$kver" ]; then
				drm_unavail=1
			fi
		done
	fi
	if ! have dkms; then
		if [ "$fam" = zypper ] && ! zypper --non-interactive se -x dkms >/dev/null 2>&1; then
			zypper_no_dkms=1
		else
			need dkms dkms
		fi
	fi
	if ! has_libc32; then
		case $fam in
		apt)
			dpkg --print-foreign-architectures 2>/dev/null | grep -qx i386 || i386=1
			need "the 32-bit C library (for 32-bit programs)" 'libc6:i386' ;;
		dnf) need "the 32-bit C library (for 32-bit programs)" glibc.i686 ;;
		zypper) need "the 32-bit C library (for 32-bit programs)" glibc-32bit ;;
		pacman)
			if pacman -Si lib32-glibc >/dev/null 2>&1; then
				need "the 32-bit C library (for 32-bit programs)" lib32-glibc
			else
				no_compat32=1
			fi ;;
		*) need "the 32-bit C library (for 32-bit programs)" - ;;
		esac
	fi
	if [ "$fam" = dnf ] && ! rpm -q elfutils-libelf-devel >/dev/null 2>&1; then
		if dnf info elfutils-libelf-devel >/dev/null 2>&1; then
			need_opt "ELF library development headers (for kernel module builds)" elfutils-libelf-devel
		fi
	fi
}

pm_line() {   # the commands pm_install runs, for the question
	case $fam in
	apt) [ "$i386" = 0 ] || printf 'dpkg --add-architecture i386; '; printf 'apt-get update; apt-get install -y%s' "$pkgs" ;;
	dnf) printf 'dnf install -y%s' "$pkgs" ;;
	zypper) printf 'zypper -n install%s' "$pkgs" ;;
	pacman) printf 'pacman -S --needed --noconfirm%s' "$pkgs" ;;
	esac
}

pm_install() {
	installed_pkgs=''
	# shellcheck disable=SC2086
	case $fam in
	apt)
		{ [ "$i386" = 0 ] || dpkg --add-architecture i386; } && apt-get update || return 1
		for p in $pkgs; do
			case " $staged_pkgs " in
			*" $p "*)
				if ! apt_pkg_available "$p"; then
					note "Warning: staged kernel header package $p is not available in apt cache; skipping it."
					add notes "staged kernel header package $p is not available in apt cache (skipped)"
					continue
				fi ;;
			esac
			installed_pkgs="$installed_pkgs $p"
		done
		[ -n "$installed_pkgs" ] || return 0
		DEBIAN_FRONTEND=noninteractive apt-get install -y $installed_pkgs ;;
	dnf) installed_pkgs=$pkgs; dnf install -y $pkgs ;;
	zypper) installed_pkgs=$pkgs; zypper -n install $pkgs ;;
	pacman) installed_pkgs=$pkgs; pacman -S --needed --noconfirm $pkgs ;;
	esac
}

# prerequisites <driver>: 0 when nothing is missing or the missing packages were installed after one confirmation.
prerequisites() {
	missing_prereqs "$1"
	if [ "$drm_unavail" = 1 ] && [ "$drm_unavail_noted" = 0 ]; then
		drm_unavail_noted=1
		drm_missing_hint
		add notes "kernel $kver lacks drm_display_helper and linux-modules-extra-$kver is unavailable: install linux-generic (with linux-modules-extra) and reboot"
	fi
	if [ "$zypper_no_dkms" = 1 ] && [ "$zypper_dkms_noted" = 0 ]; then
		zypper_dkms_noted=1
		note "Warning: dkms is unavailable in configured zypper repositories; continuing without DKMS."
		add notes "dkms is unavailable in configured zypper repositories; continued without DKMS"
	fi
	if [ "$no_compat32" = 1 ] && [ "$multilib_noted" = 0 ]; then
		multilib_noted=1
		note "Note: lib32-glibc skipped because [multilib] is disabled in /etc/pacman.conf (passing --no-install-compat32-libs to NVIDIA's installer)."
		add notes "lib32-glibc skipped because [multilib] is disabled in /etc/pacman.conf (--no-install-compat32-libs used)"
	fi
	[ -n "$miss" ] || return 0
	note
	note "Step: prerequisites"
	note "Missing: $miss."
	if [ "$fam" = none ]; then
		if [ -z "$req_miss" ]; then
			if [ -n "$staged_miss" ]; then
				note "Warning: no apt, dnf, zypper or pacman found; staged kernel headers are missing ($staged_miss). Continuing with the running kernel $kver."
				add notes "staged kernel headers missing: $staged_miss"
			fi
			return 0
		fi
		note "No apt, dnf, zypper or pacman found: install them with your package manager, then run this again. Nothing was changed."
		return 1
	fi
	note "Changes: installs these packages:$pkgs"
	note "Runs: $(pm_line)"
	yn "Install them now?" || { note "Install them yourself, then run this again. Nothing was changed."; return 1; }
	pm_install || { note "Installing the packages failed (see above). Nothing else was changed."; return 1; }
	[ -z "$installed_pkgs" ] || add applied "packages installed:$installed_pkgs"
	missing_prereqs "$1"
	[ -n "$miss" ] || return 0
	if [ -z "$req_miss" ]; then
		if [ -n "$staged_miss" ]; then
			note "Warning: staged kernel headers are still missing ($staged_miss); continuing with the running kernel $kver."
			add notes "staged kernel headers still missing: $staged_miss"
		fi
		if [ -n "$opt_miss" ]; then
			note "Warning: optional prerequisites are still missing ($opt_miss); continuing."
			add notes "optional prerequisites still missing: $opt_miss"
		fi
		return 0
	fi
	case $req_miss in
	*"headers of the running kernel"*)
		note "The headers of the running kernel $kver are still not installed: the package manager offers only those of a newer kernel."
		note "Update the system, restart the VM into the new kernel, then run this again." ;;
	*"DRM display helper modules of the running kernel"*)
		drm_missing_hint ;;
	*) note "Still missing: $req_miss. Install them yourself, then run this again." ;;
	esac
	return 1
}

# driver_packages: the packages that own the installed driver's files (libcuda, nvidia-smi), one per line; nothing
# when NVIDIA's .run installer put them there.
driver_packages() {
	l=$(ldconfig -p 2>/dev/null | awk '$1 == "libcuda.so.1" && /x86-64/ { sub(/^.*=>[ \t]*/, ""); print; exit }')
	for f in $l ${l:+$(readlink -f -- "$l")} $(command -v nvidia-smi 2>/dev/null); do
		case $fam in
		apt) p=$(dpkg-query -S -- "$f" 2>/dev/null) && printf '%s\n' "$p" | grep -v '^diversion' | sed 's/: \/.*$//' | tr ',' '\n' ;;
		dnf | zypper) p=$(rpm -qf --qf '%{NAME}\n' -- "$f" 2>/dev/null) && printf '%s\n' "$p" ;;
		pacman) p=$(pacman -Qoq -- "$f" 2>/dev/null) && printf '%s\n' "$p" ;;
		esac
	done | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' | awk 'NF && !seen[$0]++'
}

# remove_driver: removes the installed NVIDIA driver; the remover's exit code.
remove_driver() {
	pk=$(driver_packages)
	if [ -n "$pk" ]; then
		pk=$(printf '%s\n' "$pk" | tr '\n' ' ')
		note "The installed driver comes from the packages $pk; they are removed with the package manager."
		# shellcheck disable=SC2086
		case $fam in
		apt) DEBIAN_FRONTEND=noninteractive apt-get remove -y $pk ;;
		dnf) dnf remove -y $pk ;;
		zypper) zypper -n remove $pk ;;
		pacman) pacman -R --noconfirm $pk ;;
		esac
	elif command -v nvidia-uninstall >/dev/null 2>&1; then nvidia-uninstall --silent
	else
		[ -n "$src" ] || disc_driver
		[ -n "$src" ] || { note "No nvidia-uninstall and no NVIDIA installer were found to remove the driver."; return 1; }
		sh "$src" --uninstall --silent
	fi
}

# ---- the desktop, which must not run while NVIDIA's installer changes the driver

dm_stopped=0
session_type() {   # the type of the login session this runs in (x11, wayland, tty...), empty when unknown
	if [ "${GS_SESSION_TYPE+set}" ]; then printf '%s\n' "$GS_SESSION_TYPE"; return; fi
	id=$(sed -n 's|.*/session-\([^/]*\)\.scope.*|\1|p' /proc/self/cgroup 2>/dev/null | head -n 1)
	[ -z "$id" ] || loginctl show-session "$id" -p Type --value 2>/dev/null
}
desktop_stop() {   # 0 when no desktop runs or it was stopped
	command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet display-manager.service 2>/dev/null || return 0
	note
	note "Step: the desktop"
	note "The desktop is running, and NVIDIA's installer cannot change the driver while it runs."
	case $(session_type) in
	x11 | wayland | mir)
		note "This terminal belongs to the desktop, which would close it. Switch to a text console (Ctrl+Alt+F3) or log in"
		note "over ssh, and run the same command there. Nothing was changed."
		return 1 ;;
	esac
	note "Changes: stops the desktop (display-manager.service) and starts it again when NVIDIA's installer is done."
	yn "Stop the desktop now?" || { note "The desktop keeps running. Nothing was changed."; return 1; }
	systemctl stop display-manager.service || { note "The desktop could not be stopped. Nothing was changed."; return 1; }
	dm_stopped=1
}
desktop_start() {
	[ "$dm_stopped" = 1 ] || return 0
	dm_stopped=0
	if systemctl start display-manager.service; then note "The desktop was started again."
	else note "The desktop did not start again: run 'systemctl start display-manager.service' or restart the VM."; fi
}

summary() {
	desktop_start
	note
	note "Summary"
	[ -z "$applied" ] || { note "Done:"; printf '%s' "$applied"; }
	[ -z "$kept" ] || { note "Already in place:"; printf '%s' "$kept"; }
	[ -z "$skipped" ] || { note "Skipped:"; printf '%s' "$skipped"; }
	[ -z "$notes" ] || { note "Notes:"; printf '%s' "$notes"; }
	[ -n "$applied$kept$skipped" ] || note "Nothing to do."
	if [ "$restart" = 1 ]; then note "Restart the VM so the nvidia module picks up the change."
	elif [ "$reload" = 1 ]; then note "Restart running CUDA programs and the X desktop (or the VM) so they load the changed driver files."
	else note "No VM restart is needed."; fi
	note "The tools do not modify the guest kernel driver, and nothing of theirs keeps running."
	exit "$rc"
}

if [ "$un" = 1 ]; then what="removes"; else what="installs NVIDIA's guest driver when needed and changes"; fi
note "geforce-sriov guest tools: this $what files and settings in the guest."
note "The guest kernel driver is not modified. The tools run once and leave nothing running."

fam=$(pkg_family)
cur=$(installed_version)
src='' srcver=''
ampere_only=0
if [ "$un" = 0 ]; then
	disc_driver
	detect_nvidia_generations
	if [ "$force_patch" = 0 ] && [ "$nv_total" -gt 0 ] && [ "$nv_ampere" -eq "$nv_total" ]; then
		ampere_only=1
	fi
fi

run_nv_installer() {
	_src=$1
	set -- --silent --kernel-module-type=proprietary
	command -v dkms >/dev/null 2>&1 && set -- "$@" --dkms
	[ "$no_compat32" = 1 ] && set -- "$@" --no-install-compat32-libs
	note "Running NVIDIA's installer: sh $_src $*"
	sh "$_src" "$@"
}

# ---- install: NVIDIA's guest driver
plan='' prc=''
action='patch'
if [ "$un" = 0 ]; then
	note
	note "Step: NVIDIA's guest driver"
	if [ -z "$cur" ]; then
		action=none
		if [ -z "$src" ]; then
			note "No NVIDIA driver is installed, and this disc carries no NVIDIA guest driver."
			note "Install NVIDIA's vGPU guest driver, then run this again."
		else
			note "No NVIDIA driver is installed. This disc carries NVIDIA's guest driver $srcver."
			if yn "Install NVIDIA's guest driver $srcver from this disc now?"; then action=install
			else add skipped "NVIDIA's guest driver (the other steps need it)"; fi
		fi
	else
		# replace is possible with the disc's driver
		canr=0
		[ -n "$src" ] && canr=1
		if [ "$ampere_only" = 1 ]; then
			plan=''
			prc=0
		else
			prerequisites 0 || { rc=1; add skipped "every step (python3 is missing)"; summary; }
			plan=$(driver_files plan 2>&1)
			prc=$?
		fi
		def=p
		[ "$canr" = 1 ] && [ "$srcver" != "$cur" ] && def=r
		if [ "$canr" = 1 ]; then
			note "NVIDIA driver $cur is installed; this disc carries $srcver."
		else note "NVIDIA driver $cur is installed."; fi
		# a kernel update without dkms leaves no nvidia module for the running kernel: installing the driver again builds it
		if command -v modinfo >/dev/null 2>&1 && ! modinfo -k "$kver" nvidia >/dev/null 2>&1; then
			note "NVIDIA's kernel module is not built for the running kernel $kver (dkms was not installed with the driver)."
			if [ "$canr" = 1 ]; then def=r
			else add notes "NVIDIA's kernel module is not built for the running kernel $kver: install NVIDIA's driver again (dkms installed), or put it on this disc and run this again"; fi
		fi
		# NVIDIA's open kernel module never works with this host; its license tells it, as on the host
		openmod=0
		if command -v modinfo >/dev/null 2>&1 && [ "$(modinfo -k "$kver" -F license nvidia 2>/dev/null)" = "Dual MIT/GPL" ]; then
			openmod=1
			note "NVIDIA's open kernel module is installed. This host needs NVIDIA's proprietary kernel module."
			[ "$canr" = 1 ] && def=r
		fi
		if [ -n "$existing" ]; then
			choice=${existing%"${existing#?}"}
			[ "$choice" = p ] || [ "$canr" = 1 ] || die "--existing=replace: no NVIDIA driver to replace it with is on this disc; nothing was changed"
			[ "$choice" = p ] && [ "$openmod" = 1 ] && die "$openmsg"
			note "--existing=$existing chooses: $existing."
		elif [ "$canr" = 0 ] || { [ "$def" = p ] && [ "$prc" = 0 ] && ! printf '%s\n' "$plan" | grep -q '^patch	'; }; then
			choice=p   # nothing to replace it with (the file step asks), or the same version already patched
		elif [ "$yes" = 1 ]; then
			choice=$def
			if [ "$def" = r ]; then note "--yes chooses replace."; else note "--yes chooses patch."; fi
		else
			note "  [r] replace: put the saved original files back, remove driver $cur, install $srcver, then make the changes"
			note "  [p] patch: change the installed driver's files, all or nothing"
			note "  [s] skip: leave the installed driver as it is"
			if [ "$def" = r ]; then opts='R/p/s'; else opts='r/P/s'; fi
			while :; do
				printf 'What should the tools do with the installed driver? [%s] ' "$opts"
				read -r ans || { echo; ans=s; }
				case $ans in
				'') choice=$def; break ;;
				r | R) choice=r; break ;;
				p | P) choice=p; break ;;
				s | S) choice=s; break ;;
				esac
			done
		fi
		case $choice in
		r) action=replace ;;
		s) action=skip; add skipped "NVIDIA driver $cur is left as it is (no driver file is changed)" ;;
		esac
		{ [ "$choice" = p ] || [ "$choice" = s ]; } && [ "$openmod" = 1 ] && die "$openmsg"
	fi

	if [ "$action" = install ] || [ "$action" = replace ]; then
		prerequisites 1 || { rc=1; add skipped "NVIDIA's guest driver (prerequisites missing)"; summary; }
		desktop_stop || { rc=1; add skipped "NVIDIA's guest driver (the desktop is running)"; summary; }
		if [ "$action" = replace ]; then
			if [ -n "$(driver_files saved 2>/dev/null)" ]; then
				driver_files revert || { rc=1; add skipped "the driver replacement (the original files could not be put back)"; summary; }
			fi
			remove_driver
			r=$?
			[ "$r" = 0 ] || { rc=$r; add skipped "the driver replacement (removing driver $cur failed, exit $r)"; summary; }
			rm -rf -- "${state:?}/$cur"
			add applied "NVIDIA driver $cur removed"
		fi
		ilogt=$(stat -c %y -- "$ilog" 2>/dev/null)   # the log of an earlier run is not read
		run_nv_installer "$src"
		irc=$?
		desktop_start
		if [ "$irc" != 0 ]; then
			if [ -d "${GS_SYSMOD:-/sys/module}/nouveau" ]; then
				note "The nouveau driver is in use. NVIDIA's installer turned it off for the next start of the VM."
				rebuild_initramfs
				note "Restart the VM, then run install.sh again."
			fi
			ilog_updated=0
			[ "$(stat -c %y -- "$ilog" 2>/dev/null)" = "$ilogt" ] || ilog_updated=1
			hdr=''
			[ "$ilog_updated" = 1 ] &&
				hdr=$(sed -n 's/.*fatal error: \(linux\/[^:]*\): No such file or directory.*/\1/p' "$ilog" 2>/dev/null | head -n1)
			if [ -n "$hdr" ]; then
				note "NVIDIA's guest driver $srcver does not build on kernel $kver: it needs the kernel header $hdr, which this kernel does not have."
				note "Start the VM with an older kernel (on a rolling distribution, its LTS kernel), then run install.sh again."
			fi
			if [ "$ilog_updated" = 1 ] && grep -qE 'drm_display_helper|CONFIG_DRM' "$ilog" 2>/dev/null; then
				drm_missing_hint
			fi
			if [ "$ilog_updated" = 1 ] && grep -qE 'Required key not available|Key was rejected by service' "$ilog" 2>/dev/null; then
				secure_boot_hint
			elif secure_boot_enabled; then
				note "Note: UEFI Secure Boot is enabled in this VM. If loading the unsigned NVIDIA kernel module failed, disable Secure Boot in the VM's OVMF/UEFI firmware settings or enroll a Machine Owner Key (MOK) with mokutil."
			fi
			die "NVIDIA's installer failed (exit $irc); see $ilog." "$irc"
		fi
		if secure_boot_enabled; then
			note "Note: UEFI Secure Boot is enabled in this VM. Enroll a Machine Owner Key (MOK) with mokutil or disable Secure Boot in OVMF/UEFI settings if the NVIDIA kernel module fails to load after reboot."
			add notes "UEFI Secure Boot is enabled: enroll a MOK key with mokutil or disable Secure Boot in OVMF/UEFI if the NVIDIA kernel module fails to load"
		fi
		add applied "NVIDIA's guest driver $srcver installed from $src"
		restart=1
		cur=$(installed_version)
		if [ "$ampere_only" = 1 ]; then
			plan=''
			prc=0
		else
			plan=$(driver_files plan 2>&1)
			prc=$?
		fi
	fi
	if [ -z "$cur" ]; then
		[ "$action" = install ] && note "The driver version cannot be read after NVIDIA's installer ran."
		add skipped "the driver setting and the driver files (NVIDIA's guest driver is not installed)"
		rc=1
		summary
	fi
fi

# ---- install: every driver file is checked before anything changes
if [ "$un" = 0 ] && [ "$action" != skip ] && [ "$ampere_only" = 0 ]; then
	case $prc in
	0) printf '%s\n' "$plan" | grep -q '^unrecognized	' &&
		add skipped "driver files (this NVIDIA driver version is not recognized; the guest tools have nothing to apply)" ;;
	*)
		note
		note "Step: the driver files"
		if printf '%s\n' "$plan" | grep -q '^mismatch	'; then
			note "These files of driver $cur do not match what this guest-tools release expects, so nothing was changed:"
			printf '%s\n' "$plan" | sed -n 's/^mismatch	\([^	]*\)	\(.*\)$/  - \1: \2/p'
			note "Replace the driver with the one on this disc instead (--existing=replace) when it carries one."
			add skipped "every step (the driver files do not match; nothing was changed)"
		else
			printf '%s\n' "$plan" | grep -v '^\(patch\|already\|unchanged\|needs\|skipped\)	' | sed '/^$/d'
			add skipped "every step (the driver files could not be checked; nothing was changed)"
		fi
		rc=1
		summary ;;
	esac
fi

# ---- install: NVIDIA's .run installer leaves its DKMS source's pahole.sh without the execute bit; on a kernel whose headers
# build module BTF, a kernel update then fails NVIDIA's DKMS rebuild
if [ "$un" = 0 ] && [ "$action" != skip ]; then
	f=$usrsrc/nvidia-$cur/pahole.sh
	if [ -f "$f" ] && [ ! -x "$f" ]; then
		chmod a+x -- "$f" || die "cannot make $f executable"
		add applied "NVIDIA's DKMS source: pahole.sh made executable (NVIDIA's installer leaves it 0644; kernels with BTF headers fail the module rebuild without it)"
	fi
	if [ "$action" = install ] || [ "$action" = replace ]; then
		build_staged_dkms
	fi
fi

# ---- install: the driver setting
if [ "$un" = 0 ] && [ "$ampere_only" = 1 ]; then
	note
	note "Step: the driver setting and driver files"
	note "Ampere-only NVIDIA GPU detected: NVIDIA's stock guest driver needs no guest patches or modprobe setting on Ampere."
	note "Skipped writing $conf and patching driver files. Pass --force-patch to apply them anyway."
	add skipped "driver setting and driver files (Ampere-only guest: stock driver needs no guest patches; use --force-patch to override)"
elif [ "$un" = 0 ]; then
	if [ "$force_patch" = 0 ] && [ "$nv_ada" -gt 0 ] && [ "$nv_blackwell" = 0 ] && [ "$nv_other" = 0 ]; then
		dwords="RMSetVgpuGspPluginOffloadMode=0"
	else
		dwords="RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6"
	fi
	want="options nvidia NVreg_RegistryDwords=\"$dwords\""
	note
	note "Step: the driver setting"
	if [ "$(cat -- "$conf" 2>/dev/null)" = "$want" ]; then
		note "Already in $conf."
		add kept "driver setting"
	else
		note "Changes: writes one line to $conf ($dwords) and rebuilds the initramfs."
		note "Solves: without it the NVIDIA driver in this guest cannot start the GPU."
		note "Needed here because this host runs NVIDIA's driver with its resource manager on the host CPU."
		if ask "Without this setting the GPU will not work in this guest."; then
			{ mkdir -p -- "$(dirname -- "$conf")" && printf '%s\n' "$want" >"$conf"; } || die "cannot write $conf"
			rebuild_initramfs
			add applied "driver setting written to $conf"
			restart=1
		else
			add skipped "driver setting (the GPU will not work in this guest)"
		fi
	fi
	for f in "$(dirname -- "$conf")"/*.conf; do
		[ "$f" = "$conf" ] || ! grep -qs 'NVreg_RegistryDwords' "$f" || note "Warning: $f also sets NVreg_RegistryDwords and can override $conf."
	done
fi

# ---- the driver files: one question for the set
if [ "$un" = 0 ]; then
	if [ "$action" = skip ] || [ "$ampere_only" = 1 ]; then files=''
	else
		files=$(printf '%s\n' "$plan" | sed -n 's/^patch	//p')
		for f in $(printf '%s\n' "$plan" | sed -n 's/^already	//p'); do add kept "$f already patched"; done
		while IFS='	' read -r f why; do
			[ -z "$f" ] || add skipped "$f (does not match the expected binary pattern for driver $cur ($why); left unchanged)"
		done <<EOF
$(printf '%s\n' "$plan" | sed -n 's/^skipped	//p')
EOF
		while IFS= read -r f; do
			[ -z "$f" ] || add kept "$f needs no change on driver $cur"
		done <<EOF
$(printf '%s\n' "$plan" | sed -n 's/^unchanged	//p')
EOF
		while IFS='	' read -r f libs; do
			[ -n "$f" ] || continue
			add notes "the X driver $f needs these libraries, which are not installed: $libs; install them with your package manager"
		done <<EOF
$(printf '%s\n' "$plan" | sed -n 's/^needs	//p')
EOF
	fi
else
	removedrv=0
	if [ "$keep" = 0 ] && [ -n "$cur" ]; then
		note
		note "Step: NVIDIA's guest driver"
		if [ "$yes" = 1 ]; then
			note "--yes removes NVIDIA's guest driver $cur too (--keep-driver keeps it)."
			removedrv=1
		else
			note "Yes removes the driver, also when you installed it yourself. No keeps it as NVIDIA shipped it, and the GPU"
			note "stops working in this VM until you run install.sh again."
			yn "Remove NVIDIA's guest driver too?" && removedrv=1
		fi
	fi
	files=$(driver_files saved) || { add skipped "driver files (they could not be checked)"; rc=1; }
fi
if [ -n "$files" ]; then
	note
	note "Step: the driver files"
	if [ "$un" = 0 ]; then
		note "Changes: patches a few bytes of each of these NVIDIA user-space files; the originals are saved first:"
		printf '%s\n' "$files" | sed 's/^/  /'
		note "Solves: lets the guest's NVIDIA components work with this host's configuration record."
		case $files in *nvidia_drv.so*) note "The X driver nvidia_drv.so can then start a desktop on this host type." ;; esac
		note "Your NVIDIA license is still required and still checked."
		note "Restore: uninstall.sh puts the originals back."
		lost="The driver files stay as NVIDIA shipped them, without the fix for this host's configuration record."
	else
		note "Changes: puts the saved originals of these NVIDIA user-space files back:"
		printf '%s\n' "$files" | sed 's/^/  /'
		lost="The files keep the patch."
	fi
	if [ "$un" = 1 ] && [ "$removedrv" = 1 ]; then
		note "Needed before the driver is removed, so NVIDIA's uninstaller finds its own files."
		go=0
	else ask "$lost"; go=$?; fi
	if [ "$go" = 0 ]; then
		if [ "$un" = 0 ]; then driver_files apply; else driver_files revert; fi
		frc=$?
		if [ "$un" = 0 ]; then verb=patched; else verb=restored; fi
		if [ "$frc" = 0 ]; then
			for f in $files; do add applied "$f $verb"; done
			reload=1
		else
			add skipped "driver files (failed, see the messages above; driver-files.sh status shows each file)"
			rc=1
		fi
	else add skipped "$lost"; fi
fi

if [ "$un" = 0 ]; then summary; fi

# ---- uninstall: the setting, then the driver
if [ -e "$conf" ]; then
	note
	note "Step: the driver setting"
	note "Changes: removes $conf and rebuilds the initramfs."
	note "After this, the NVIDIA driver in this guest cannot start the GPU until you run install.sh again."
	if ask "The setting stays; the GPU keeps working."; then
		rm -f -- "$conf" || die "cannot remove $conf"
		rebuild_initramfs
		add applied "driver setting removed"
		restart=1
	else
		add skipped "driver setting (it stays)"
	fi
fi
if [ "$removedrv" = 1 ]; then
	note
	note "Step: removing NVIDIA's guest driver $cur"
	if [ "$rc" != 0 ]; then
		add skipped "NVIDIA's guest driver (the driver files were not put back, see above)"
	elif remove_driver; then
		rm -rf -- "${state:?}/$cur"
		add applied "NVIDIA's guest driver $cur removed"
		restart=1
	else
		add skipped "NVIDIA's guest driver (its removal failed, see above)"
		rc=1
	fi
fi
summary
