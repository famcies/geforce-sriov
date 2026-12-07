#!/bin/sh
# SPDX-License-Identifier: MIT
# install.cmd and uninstall.cmd cannot run here (no cmd.exe), so their argument handling is checked as text:
# every argument is scanned for /yes before the administrator check (uninstall.cmd /yes is unattended), the
# no-argument elevation (a double-click) leaves out -ArgumentList, which Windows PowerShell 5.1 rejects when empty,
# and that path pauses so the window does not close on an error. shift also shifts %0, so no .cmd reads its own path
# (%0, %~dp0, %~f0, ...) after its first shift: install.cmd with an argument once ran C:\windows\install.ps1.
set -u
here=$(CDPATH="" cd -- "$(dirname -- "$0")" && pwd)
cmd=$here/../../guest-tools/install.cmd
un=$here/../../guest-tools/uninstall.cmd
fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1"; fail=1; }
line() { grep -n -m1 -- "$1" "$2" | cut -d: -f1; }

scan=$(line 'for %%A in (%\*) do if /i "%%~A"=="/yes"' "$cmd")
admin=$(line 'net session' "$cmd")
if [ -n "$scan" ] && [ -n "$admin" ] && [ "$scan" -lt "$admin" ]; then ok "install.cmd looks for /yes in every argument before the administrator check"
else bad "install.cmd looks for /yes in every argument before the administrator check"; fi

if grep -q 'install.cmd" %\* /uninstall' "$un"; then ok "uninstall.cmd passes its own arguments through, /uninstall last"
else bad "uninstall.cmd passes its own arguments through, /uninstall last"; fi

plain=$(sed -n '/^:elevate_plain/,/^:parse/p' "$cmd")
if [ -n "$plain" ] && ! printf '%s\n' "$plain" | grep -q ArgumentList &&
	printf '%s\n' "$plain" | grep -q -- '-Wait -PassThru' &&
	printf '%s\n' "$plain" | grep -q 'exit \$p\.ExitCode' &&
	printf '%s\n' "$plain" | grep -q '^if not "%GS_RC%"=="0" pause$' &&
	printf '%s\n' "$plain" | grep -q '^exit /b %GS_RC%$' &&
	! printf '%s\n' "$plain" | grep -q '^pause$'; then ok "a double-click elevation waits without -ArgumentList, propagates exit code, and avoids simultaneous pause"
else bad "a double-click elevation waits without -ArgumentList, propagates exit code, and avoids simultaneous pause"; fi

# uninstall.cmd always passes /uninstall, so it elevates through the with-arguments path: wait, propagate exit code, pause only on failure.
withargs=$(sed -n '/^:elevate$/,/^:elevate_plain/p' "$cmd" | sed -n '/ArgumentList .%\*/,$p')
if printf '%s\n' "$withargs" | grep -q -- '-Wait -PassThru' &&
	printf '%s\n' "$withargs" | grep -q 'exit \$p\.ExitCode' &&
	printf '%s\n' "$withargs" | grep -q '^if not "%GS_RC%"=="0" pause$' &&
	printf '%s\n' "$withargs" | grep -q '^exit /b %GS_RC%$' &&
	! printf '%s\n' "$withargs" | grep -q '^pause$'; then ok "an elevation with arguments (uninstall.cmd) waits, propagates exit code, and pauses only on failure"
else bad "an elevation with arguments (uninstall.cmd) waits, propagates exit code, and pauses only on failure"; fi

for f in "$here"/../../guest-tools/*.cmd; do
	n=$(basename "$f")
	first=$(line '^[[:space:]]*shift' "$f")
	late=$(awk -v s="${first:-0}" 's && NR > s && /%~?[a-zA-Z$:]*0/ { print NR": "$0 }' "$f")
	if [ -z "$late" ]; then ok "$n reads its own path (%0, %~dp0) only before its first shift"
	else bad "$n reads its own path after shift: $late"; fi
done
run=$(sed -n '/^:run/,$p' "$cmd")
if grep -q '^set "GS_HERE=%~dp0"' "$cmd" && printf '%s\n' "$run" | grep -q '"%GS_HERE%windows\\install.ps1"'; then ok "install.cmd runs install.ps1 from the folder it read before parsing its arguments"
else bad "install.cmd runs install.ps1 from the folder it read before parsing its arguments"; fi

for pair in '/keepdriver -KeepDriver' '/allowdriverupdates -AllowDriverUpdates' '/forcepatch -ForcePatch' '/existing:patch -Existing patch' '/existing:replace -Existing replace' '/uninstall -Uninstall'; do
	flag=${pair%% *} arg=${pair#* }
	if grep -qF "if /i \"%~1\"==\"$flag\" set \"GS_ARGS=%GS_ARGS% $arg\"" "$cmd"; then ok "install.cmd passes $flag to install.ps1 as $arg"
	else bad "install.cmd passes $flag to install.ps1 as $arg"; fi
done

# an unknown option (once /quiet) is a usage error, exit 2, as with install.sh: every known option is in the check, and
# the check comes before an option is passed on
known=$(grep -m1 'for %%O in (' "$cmd" | sed 's/.*for %%O in (\([^)]*\)).*/\1/')
check=$(line 'if not defined GS_OK goto usage' "$cmd")
pass=$(line 'if /i "%~1"=="/yes" (set' "$cmd")
usage=$(sed -n '/^:usage$/,/^:run$/p' "$cmd")
if [ "$known" = "/yes /uninstall /keepdriver /allowdriverupdates /forcepatch /existing:patch /existing:replace" ] && [ -n "$check" ] && [ -n "$pass" ] &&
	[ "$check" -lt "$pass" ] && printf '%s\n' "$usage" | grep -q '^echo usage: install.cmd' &&
	printf '%s\n' "$usage" | grep -q '^exit /b 2$'; then ok "install.cmd refuses an unknown option with the usage line and exit 2"
else bad "install.cmd refuses an unknown option with the usage line and exit 2"; fi

# as install.sh: /existing with /uninstall and /keepdriver without /uninstall are usage errors, checked once every argument is read
checks=$(sed -n '/^:check$/,/^:usage$/p' "$cmd")
if grep -q '^if "%~1"=="" goto check$' "$cmd" &&
	grep -qF 'if /i "%~1"=="/uninstall" set GS_UN=1' "$cmd" && grep -qF 'if /i "%~1"=="/keepdriver" set GS_KEEP=1' "$cmd" &&
	grep -qF 'if /i "%~1"=="/existing:patch" set GS_EXISTING=1' "$cmd" && grep -qF 'if /i "%~1"=="/existing:replace" set GS_EXISTING=1' "$cmd" &&
	grep -qF 'if /i "%~1"=="/forcepatch" set GS_FORCE=1' "$cmd" &&
	printf '%s\n' "$checks" | grep -qxF 'if defined GS_UN if defined GS_EXISTING goto usage' &&
	printf '%s\n' "$checks" | grep -qxF 'if defined GS_UN if defined GS_FORCE goto usage' &&
	printf '%s\n' "$checks" | grep -qxF 'if defined GS_KEEP if not defined GS_UN goto usage' &&
	printf '%s\n' "$checks" | grep -qx 'goto run'; then ok "install.cmd refuses /existing or /forcepatch with /uninstall and /keepdriver without /uninstall (usage, exit 2)"
else bad "install.cmd refuses /existing or /forcepatch with /uninstall and /keepdriver without /uninstall (usage, exit 2)"; fi

[ "$fail" = 0 ] || { echo "install cmd: FAILED"; exit 1; }
echo "install cmd: all passed"
