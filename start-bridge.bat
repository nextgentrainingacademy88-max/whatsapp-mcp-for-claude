@echo off
rem Starts the WhatsApp bridge. Keep this window open while you use WhatsApp with Claude.
cd /d "%~dp0whatsapp-bridge"
set CGO_ENABLED=1
go run .
pause
