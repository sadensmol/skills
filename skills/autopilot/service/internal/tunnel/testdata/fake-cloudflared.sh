#!/bin/sh
# Fake cloudflared: logs its argv, then prints a quick tunnel banner on stderr as the real one does.
# FAKE_CF_MODE=noquit keeps it running after the banner; exit leaves without a URL.
echo "$*" >> "$FAKE_CF_DIR/argv.log"
if [ "$FAKE_CF_MODE" = "exit" ]; then
  echo "failed to request quick Tunnel" >&2
  exit 1
fi
echo "INF Requesting new quick Tunnel on trycloudflare.com..." >&2
echo "INF |  https://brave-fox-12.trycloudflare.com                                           |" >&2
exec sleep 30
