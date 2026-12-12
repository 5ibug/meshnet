@echo off
setlocal
rem MeshNet client launcher - runs meshnet.exe as Administrator.
net session >nul 2>&1
if %errorlevel% neq 0 (
  powershell -NoProfile -Command "Start-Process -FilePath '%~f0' -Verb RunAs"
  exit /b
)
cd /d "%~dp0"
title MeshNet

rem Allow ping from other MeshNet devices (once)
netsh advfirewall firewall show rule name="MeshNet ICMP" >nul 2>&1
if %errorlevel% neq 0 (
  netsh advfirewall firewall add rule name="MeshNet ICMP" protocol=icmpv4:8,any dir=in action=allow remoteip=10.88.0.0/16 >nul
)

rem Allow inbound P2P UDP for meshnet.exe (re-created each run in case the folder moved)
netsh advfirewall firewall delete rule name="MeshNet P2P" >nul 2>&1
netsh advfirewall firewall add rule name="MeshNet P2P" dir=in action=allow protocol=UDP program="%~dp0meshnet.exe" >nul

if exist "%ProgramData%\MeshNet\state.json" goto run
echo First run: a browser window will open to approve this device.
echo No account yet? You can sign up on the same page.
meshnet.exe up
goto end

:run
meshnet.exe up

:end
echo.
echo MeshNet stopped.
pause
