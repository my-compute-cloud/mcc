#!/bin/sh
# Starts headscale, gives it its policy and the broker an API key on first boot, then runs the
# broker. The container ends when either does.
set -eu

: "${HEADSCALE_SERVER_URL:?set HEADSCALE_SERVER_URL to the URL clients log in with, such as the TCP proxy http://host:port}"
: "${HEADSCALE_BASE_DOMAIN:?set HEADSCALE_BASE_DOMAIN to the MagicDNS domain, such as ts.example.com}"
: "${BROKER_TOKEN:?set BROKER_TOKEN to a random string of 32 characters or more}"

mkdir -p /var/lib/headscale /var/run/headscale
sed -e "s#@SERVER_URL@#${HEADSCALE_SERVER_URL}#" -e "s#@BASE_DOMAIN@#${HEADSCALE_BASE_DOMAIN}#" \
	/etc/headscale/config.template.yaml >/etc/headscale/config.yaml

headscale serve &
hs=$!
br=
trap 'kill $hs $br 2>/dev/null; wait' TERM INT

tries=0
until headscale users list >/dev/null 2>&1; do
	tries=$((tries + 1))
	if [ "$tries" -gt 60 ] || ! kill -0 "$hs" 2>/dev/null; then
		echo "headscale did not start" >&2
		exit 1
	fi
	sleep 1
done

if ! headscale policy get >/dev/null 2>&1; then
	headscale policy set -f /etc/headscale/policy.hujson
	echo "loaded the starting policy; change it with: headscale policy set -f FILE"
fi

key=/var/lib/headscale/broker-api-key
if [ ! -s "$key" ]; then
	umask 077
	headscale apikeys create --expiration 3650d | awk 'NF { k = $0 } END { print k }' >"$key.tmp"
	mv "$key.tmp" "$key"
	echo "made the broker's API key"
fi

HEADSCALE_API_KEY_FILE="$key" HEADSCALE_URL=http://127.0.0.1:8080 mcc-tailnet-broker &
br=$!

while kill -0 "$hs" 2>/dev/null && kill -0 "$br" 2>/dev/null; do
	sleep 5
done
echo "headscale or the broker stopped" >&2
kill "$hs" "$br" 2>/dev/null || true
exit 1
