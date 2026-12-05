@echo off
rem Run from anywhere, this acts on this checkout, as the .sh twin does: from another
rem directory it worked on whatever repository was there.
setlocal
cd /d "%~dp0" || exit /b 1

rem The token stays inside setlocal (it used to remain set in the calling console), and a
rem gittoken that was not read stops the script: the for below fails without an error
rem level, and git then ran with an empty or left-over GITTOKEN. "echo off" also keeps
rem the command line, token included, off the screen.
set "GITTOKEN="
if not exist gittoken (
    echo gittoken not found in %CD% 1>&2
    exit /b 1
)
for /F "delims== tokens=1,* eol=#" %%i in (gittoken) do set "%%i=%%~j"
if not defined GITTOKEN (
    echo gittoken holds no GITTOKEN=... line 1>&2
    exit /b 1
)

git pull  https://barlone:%GITTOKEN%@github.com/barlone/photostore.git
