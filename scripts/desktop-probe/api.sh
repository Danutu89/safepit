#!/bin/bash
# The desktop API on the image of a template: sourced by run.sh here and by
# ../docker-probe/run.sh. Needs SAFEPIT_API_KEY, SAFEPIT_URL and a sandbox with
# a desktop. desktop_api ID prints a line per check and fails if one did.
# shellcheck disable=SC2016 # the sandbox expands them

# dreq METHOD PATH [CURL_ARGS]: the answer of the API for sandbox $d_id.
dreq() {
  curl -sS -m 120 -X "$1" -H @/tmp/desktop-auth "$SAFEPIT_URL/v1/sandboxes/$d_id/desktop/$2" "${@:3}"
}
act() { dreq POST action -d "$1" | jq -c .; }
dcheck() {
  if [ "$2" = "$3" ]; then echo "ok    $1"; else echo "FAIL  $1: want '$2', got '${3:0:300}'"; d_failed=1; fi
}
# within SECONDS WANT SCRIPT: what the script prints in the sandbox, once it is WANT.
within() {
  local out='' end=$((SECONDS + $1))
  while [ $SECONDS -lt $end ]; do
    out="$(sp exec --user dev --timeout 60s --shell "$3" "$d_id" < /dev/null 2>&1)"
    [ "$out" != "$2" ] || break
    sleep 0.5
  done
  echo "$out"
}
# stream PATH [CURL_ARGS]: the status that somebody with the link $link gets.
stream() {
  curl -sS -m 20 -o /dev/null -w '%{http_code}' -H "Host: $(cut -d/ -f3 <<< "$link")" "${@:2}" \
    "$SAFEPIT_URL/$(cut -d/ -f4- <<< "${link%%\?*}")$1" 2>/dev/null
}

desktop_api() {
  local d_id="$1" d_failed=0 link size slow="${DESKTOP_WAIT:-60}" # seconds
  local up=(-H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==')
  (umask 077; printf 'Authorization: Bearer %s\n' "$SAFEPIT_API_KEY" > /tmp/desktop-auth)

  dreq POST stop > /dev/null
  dcheck "a stopped desktop is installed, not running" "true false" "$(dreq GET status | jq -r '"\(.installed) \(.running)"')"
  dcheck "and has no picture" 409 "$(dreq GET screenshot -o /dev/null -w '%{http_code}')"
  dcheck "it starts, with its viewer" "true true" "$(dreq POST start | jq -r '"\(.running) \(.viewer)"')"
  size="$(dreq GET status | jq -r '"\(.width)x\(.height)"')"
  dreq GET screenshot -o /tmp/screen.png
  # The size is in the first chunk of a PNG.
  dcheck "a screenshot is a PNG of the size of the screen" "$size" \
    "$(od -An -tu1 -j16 -N8 /tmp/screen.png | awk '{print $1*16777216+$2*65536+$3*256+$4 "x" $5*16777216+$6*65536+$7*256+$8}')"

  dcheck "the mouse goes where it is told" '{"x":321,"y":234}' "$(act '{"action":"move","x":321,"y":234}')"
  dcheck "and says where it is" '{"x":321,"y":234}' "$(act '{"action":"cursor_position"}')"
  dcheck "a place off the screen is refused" 400 "$(dreq POST action -o /dev/null -w '%{http_code}' -d '{"action":"click","x":99999,"y":1}')"

  # A real terminal takes the keys: what was typed is what its shell gets.
  sp exec --user dev --shell 'rm -f /tmp/typed; pkill -x xfce4-terminal' "$d_id" < /dev/null
  # Its shortcut works once the session has started, a little after the screen.
  for _ in 1 2 3 4 5 6; do
    act '{"action":"press","keys":["ctrl","alt","t"]}' > /dev/null
    [ "$(within $((slow / 6)) yes 'export DISPLAY=:1; pgrep -x bash -t pts/0 >/dev/null && xdotool search --onlyvisible --class xfce4-terminal >/dev/null && echo yes')" != yes ] || break
  done
  sleep $((slow / 60))
  act '{"action":"click","x":500,"y":400}' > /dev/null
  act '{"action":"type","text":"echo \"Țară & {ok}\" > /tmp/typed\n"}' > /dev/null
  dcheck "text is typed into the window, also what no key has" 'Țară & {ok}' "$(within "$slow" 'Țară & {ok}' 'cat /tmp/typed')"
  act '{"action":"type","text":"sleep 1000"}' > /dev/null
  act '{"action":"press","keys":["enter"]}' > /dev/null
  dcheck "a key is pressed" yes "$(within "$slow" yes 'pgrep -x sleep >/dev/null && echo yes')"
  act '{"action":"press","keys":["ctrl","c"]}' > /dev/null
  dcheck "and keys together" gone "$(within "$slow" gone 'pgrep -x sleep >/dev/null || echo gone')"

  link="$(dreq POST stream | jq -r .url)"
  dcheck "a link opens the page without a key" 200 "$(stream '')"
  dcheck "and shows the screen" 101 "$(stream websockify -m 3 "${up[@]}")"
  dcheck "a changed link doesn't" 401 "$(link="${link/.v./.c.}" stream '')"
  dcheck "links are revoked" 204 "$(dreq DELETE stream -o /dev/null -w '%{http_code}')"
  dcheck "and don't open anymore" 401 "$(stream '')"
  return $d_failed
}
