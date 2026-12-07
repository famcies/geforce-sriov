@echo off
rem The guest tools step for a Windows guest. It runs once and leaves nothing running. Asks before each change; "install.cmd /yes"
rem asks nothing, does not pause and returns the result as its exit code (0 done, 1 failed, 2 usage, or the exit code of
rem NVIDIA's installer when it fails). An unknown option, /existing with /uninstall or /keepdriver
rem without /uninstall prints the usage line and returns 2, as install.sh does.
rem "/existing:patch" or "/existing:replace" chooses what happens to an installed NVIDIA driver without a question.
rem "/allowdriverupdates" leaves out the block on driver installs for the NVIDIA vGPU device (and lifts one of the tools).
rem "/forcepatch" overrides the Ampere-only auto-skip and applies the driver setting and file patches anyway.
rem "install.cmd /uninstall" (uninstall.cmd) removes NVIDIA's driver and the changes; "/keepdriver" keeps NVIDIA's driver.
rem This file and its folder are read once, here: the argument loop's shift also shifts %0, so %~dp0 and %~f0 after it name C:\.
set "GS_SELF=%~f0"
set "GS_HERE=%~dp0"
set GS_YES=
for %%A in (%*) do if /i "%%~A"=="/yes" set GS_YES=1
net session >nul 2>&1
if errorlevel 1 goto elevate
goto parse
:elevate
if defined GS_YES (
	echo Administrator rights are needed.
	exit /b 1
)
echo Administrator rights are needed. Asking Windows for them...
if "%~1"=="" goto elevate_plain
powershell -NoProfile -Command "try { $p = Start-Process -Verb RunAs -Wait -PassThru -ErrorAction Stop -FilePath '%GS_SELF%' -ArgumentList '%*'; exit $p.ExitCode } catch { Write-Host $_.Exception.Message; exit 1 }"
set GS_RC=%errorlevel%
if not "%GS_RC%"=="0" pause
exit /b %GS_RC%
:elevate_plain
rem No arguments (a double-click): Windows PowerShell 5.1 rejects an empty argument list for Start-Process, so none is passed.
powershell -NoProfile -Command "try { $p = Start-Process -Verb RunAs -Wait -PassThru -ErrorAction Stop -FilePath '%GS_SELF%'; exit $p.ExitCode } catch { Write-Host $_.Exception.Message; exit 1 }"
set GS_RC=%errorlevel%
if not "%GS_RC%"=="0" pause
exit /b %GS_RC%
:parse
set GS_ARGS=
set GS_UN=
set GS_KEEP=
set GS_EXISTING=
set GS_FORCE=
:next
if "%~1"=="" goto check
set GS_OK=
for %%O in (/yes /uninstall /keepdriver /allowdriverupdates /forcepatch /existing:patch /existing:replace) do if /i "%~1"=="%%O" set GS_OK=1
if not defined GS_OK goto usage
if /i "%~1"=="/yes" (set "GS_ARGS=%GS_ARGS% -Yes" & set GS_YES=1)
if /i "%~1"=="/uninstall" set "GS_ARGS=%GS_ARGS% -Uninstall"
if /i "%~1"=="/keepdriver" set "GS_ARGS=%GS_ARGS% -KeepDriver"
if /i "%~1"=="/allowdriverupdates" set "GS_ARGS=%GS_ARGS% -AllowDriverUpdates"
if /i "%~1"=="/forcepatch" set "GS_ARGS=%GS_ARGS% -ForcePatch"
if /i "%~1"=="/existing:patch" set "GS_ARGS=%GS_ARGS% -Existing patch"
if /i "%~1"=="/existing:replace" set "GS_ARGS=%GS_ARGS% -Existing replace"
if /i "%~1"=="/uninstall" set GS_UN=1
if /i "%~1"=="/keepdriver" set GS_KEEP=1
if /i "%~1"=="/existing:patch" set GS_EXISTING=1
if /i "%~1"=="/existing:replace" set GS_EXISTING=1
if /i "%~1"=="/forcepatch" set GS_FORCE=1
shift
goto next
:check
if defined GS_UN if defined GS_EXISTING goto usage
if defined GS_UN if defined GS_FORCE goto usage
if defined GS_KEEP if not defined GS_UN goto usage
goto run
:usage
echo usage: install.cmd [/yes] [/existing:patch^|replace] [/allowdriverupdates] [/forcepatch]   (uninstall: uninstall.cmd [/yes] [/keepdriver])
if not defined GS_YES pause
exit /b 2
:run
powershell -NoProfile -ExecutionPolicy Bypass -File "%GS_HERE%windows\install.ps1"%GS_ARGS%
set GS_RC=%errorlevel%
if defined GS_YES exit /b %GS_RC%
echo.
if not "%GS_RC%"=="0" echo Finished with a problem (exit code %GS_RC%). See the messages above.
pause
exit /b %GS_RC%
