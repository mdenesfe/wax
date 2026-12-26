#!/bin/sh
# Starts Chromium on a virtual display. It listens for DevTools on loopback
# only, so socat passes connections on.
set -eu

# The page can only reach the hosts signing in needs. Everything else,
# internal addresses included, does not resolve.
rules="MAP * ~NOTFOUND"
for host in instagram.com '*.instagram.com' '*.cdninstagram.com' facebook.com '*.facebook.com' '*.facebook.net' \
	'*.fbcdn.net' '*.fbsbx.com' www.google.com www.gstatic.com www.recaptcha.net; do
	rules="$rules, EXCLUDE $host"
done

socat TCP-LISTEN:9222,fork,reuseaddr TCP:127.0.0.1:9223 &
exec xvfb-run -a -s "-screen 0 1280x1024x24 -nolisten tcp" chromium \
	--remote-debugging-port=9223 \
	--user-data-dir=/tmp/profile \
	--host-rules="$rules" \
	--no-first-run --no-default-browser-check --disable-dev-shm-usage \
	--disable-background-networking --disable-sync --disable-extensions \
	--force-device-scale-factor=2 --window-size=600,500 about:blank
