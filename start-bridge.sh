#!/usr/bin/env bash
# Starts the WhatsApp bridge. Keep this terminal open while you use WhatsApp with Claude.
cd "$(dirname "$0")/whatsapp-bridge" || exit 1
export CGO_ENABLED=1
go run .
