#!/bin/sh
# No SDK: plain HTTP with busybox wget. "-Y off" skips the proxy, which busybox would
# otherwise use even for local addresses, turning every POST into a GET.
while true; do
  m=$(wget -Y off -q -O - "$AGENTOS_URL/v1/messages/next?wait=20") || { sleep 1; continue; }
  [ -n "$m" ] || continue
  text=$(printf %s "$m" | sed 's/.*"text":"\([^"]*\)".*/\1/' | tr a-z A-Z)
  wget -Y off -q -O - --header 'Content-Type: application/json' --post-data "{\"to\":\"writer\",\"text\":\"$text\"}" "$AGENTOS_URL/v1/messages" >/dev/null && echo "REPLIED $text"
done
