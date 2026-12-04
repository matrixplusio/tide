#!/usr/bin/env sh
# Writes hack/internal-data-denylist.local.txt: the real names and addresses
# of one environment, taken from where they actually live rather than from
# anyone's memory, so the checks know them word for word.
#
#   hack/refresh-internal-denylist.sh [--accept-shrink]
#
# A list much shorter than the one it replaces is refused, the old one left
# in place: a source that answered less, or a filter that drops too much,
# looks the same as success otherwise. --accept-shrink takes it anyway.
#
# Read-only everywhere. Where it reads comes from local.mk (never committed):
#
#   LEAK_KCTX   kube context of the cluster running the production database
#   LEAK_PG_NS  its namespace            LEAK_PG_POD  its pod
#   LEAK_PG_DB  the Tide database name
#
# and, always, the kube contexts on this machine and DEV_DOMAIN. Words too
# common to forbid that would reveal something if listed here go in
# hack/internal-data-common.local.txt. Anything
# else worth hiding (a company name, an IdP client id) goes, one per line, in
# hack/internal-data-denylist.extra.local.txt, which is merged in as written,
# whole and past every filter below: put names there, never a credential. An
# extra file that exists but cannot be read stops the run, since what it
# holds is what matters most and nothing else would notice it missing.
#
# Not collected: hosts of notification channels, which the database holds
# encrypted (list them in the extra file). A token in the base64url alphabet
# splits into short pieces and can pass as a name; none of the sources read
# here should hold one, as secrets are stored encrypted.
#
# The output is itself sensitive — it lists what is being hidden — and is
# ignored by git like every *.local.* file.
set -eu
accept_shrink=
case "${1:-}" in
  --accept-shrink) accept_shrink=1 ;;
  '') ;;
  *) echo "usage: $0 [--accept-shrink]" >&2; exit 2 ;;
esac
# The list names what is being hidden: readable by its owner only, also
# when it is written afresh after being deleted.
umask 077

cd "$(dirname "$0")/.."
out=hack/internal-data-denylist.local.txt
extra=hack/internal-data-denylist.extra.local.txt
allow=hack/internal-data-allow.txt

mk() { grep -E "^$1 *[:?]?=" local.mk 2>/dev/null | head -1 | sed -E 's/^[^=]*= *//'; }
kctx=$(mk LEAK_KCTX); ns=$(mk LEAK_PG_NS); pod=$(mk LEAK_PG_POD); db=$(mk LEAK_PG_DB)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# 1. What the production Tide knows: services, applications, projects,
#    stages, image repositories, people, and every host in its settings.
if [ -n "$kctx" ] && [ -n "$pod" ]; then
  kubectl --context "$kctx" -n "${ns:-default}" exec "$pod" -c postgres -- \
    env PGOPTIONS='-c default_transaction_read_only=on' psql -d "${db:-tide}" -At -c "
    SELECT v FROM (
      SELECT payload->>'service' AS v FROM release_items
      UNION SELECT payload->>'app' FROM release_items
      UNION SELECT payload->>'project' FROM release_items
      UNION SELECT payload->>'stage' FROM release_items
      UNION SELECT payload->>'image' FROM release_items
      UNION SELECT service FROM ci_intake
      UNION SELECT ci_actor FROM ci_intake
      UNION SELECT image FROM ci_intake
      UNION SELECT name FROM users WHERE method = 'oidc'
      UNION SELECT created_by_name FROM releases
      UNION SELECT env FROM releases
      UNION SELECT u->>'kargoUrl' FROM settings, jsonb_array_elements(value->'items') u WHERE section = 'upstreams'
      UNION SELECT u->>'argocdUrl' FROM settings, jsonb_array_elements(value->'items') u WHERE section = 'upstreams'
      UNION SELECT u->>'registryUrl' FROM settings, jsonb_array_elements(value->'items') u WHERE section = 'upstreams'
      UNION SELECT u->>'name' FROM settings, jsonb_array_elements(value->'items') u WHERE section = 'upstreams'
      UNION SELECT value->>'issuer' FROM settings WHERE section = 'oidc'
      UNION SELECT chr(1) || (value->>'clientId') FROM settings WHERE section = 'oidc'
      UNION SELECT value->>'baseUrl' FROM settings WHERE section = 'system'
    ) x WHERE v IS NOT NULL AND v <> '';" > "$tmp/raw"
else
  echo "local.mk 里没有 LEAK_KCTX / LEAK_PG_POD，跳过生产数据，只用本机信息" >&2
  : > "$tmp/raw"
fi

# 2. This machine: kube contexts and the dev domain.
kubectl config get-contexts -o name 2>/dev/null >> "$tmp/raw" || :
mk DEV_DOMAIN >> "$tmp/raw"
# A link to nowhere counts as there: the file it points at is missing.
if [ -e "$extra" ] || [ -L "$extra" ]; then
  grep -vE '^[[:space:]]*(#|$)' "$extra" > "$tmp/extra" || [ $? -eq 1 ] || { echo "读不了 ${extra}，不生成" >&2; exit 1; }
  awk '{ print "\001" $0 }' "$tmp/extra" >> "$tmp/raw"
fi

# Turn raw values into words to forbid: a URL gives its host and the domain
# under it, an image reference its registry host and each path segment, a
# GKE context its project and cluster. Then drop what is too common to be
# anyone's secret, and what the allow list vouches for.
awk '
  # A token is not a name, and this file is not where secrets land. Names
  # are words joined by "-", "_" or ".", however long the whole; a token is
  # a UUID, hex, or a long run where letters and digits keep changing places.
  # Length alone cannot tell them apart: it would drop every long name, and
  # a name may end in a number or carry a version. Host names are not
  # checked at all: DNS names are public, and some are generated (those of
  # load balancers) and would look random.
  function token(w,   n, seg, i) {
    if (inhost) return 0
    if (w ~ /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/) return 1
    if (w ~ /^[0-9a-f]{16,}$/) return 1
    n = split(w, seg, /[-_.]/)
    for (i = 1; i <= n; i++) if (length(seg[i]) >= 20 && changes(seg[i]) >= 5) return 1
    return 0
  }
  # How often a word switches between letters and digits.
  function changes(s,   i, c, k, prev, n) {
    n = 0; prev = ""
    for (i = 1; i <= length(s); i++) {
      c = substr(s, i, 1)
      k = (c ~ /[0-9]/) ? "d" : (c ~ /[a-z]/) ? "l" : ""
      if (k != "" && prev != "" && k != prev) n++
      if (k != "") prev = k
    }
    return n
  }
  # An address like name@host gives both halves; a port is not part of a name.
  function add(w,   n, q, i) {
    w = tolower(w); gsub(/^[[:space:]]+|[[:space:]]+$/, "", w)
    if (w ~ /@/) { n = split(w, q, "@"); for (i = 1; i <= n; i++) add(q[i]); return }
    sub(/:[0-9]+$/, "", w)
    if (token(w)) return
    if (w != "") print w
  }
  function host(h,   n, p) {
    inhost = 1
    add(h); n = split(h, p, "."); if (n >= 3) add(p[n-1] "." p[n])
    inhost = 0
  }
  {
    v = tolower($0); gsub(/^[[:space:]]+|[[:space:]]+$/, "", v)
    # Marked with a control character no data holds: the extra file and the
    # IdP client id, listed on purpose, go out whole and are not filtered.
    if (substr(v, 1, 1) == "\001") { v = substr(v, 2); gsub(/^[[:space:]]+/, "", v); if (v != "") print "\001" v; next }
    # Ciphertext names nothing, and cut at its "/" it would leave fragments.
    if (v ~ /^enc:/) next
    # Any scheme, in any case: one not taken for a URL would have its path,
    # tokens and all, listed segment by segment below. userinfo goes first:
    # a password is not a word to list, and cutting the path first would
    # leave half of one if it held a "/".
    if (v ~ /^[a-z][a-z0-9+.-]*:\/\//) { sub(/^[a-z][a-z0-9+.-]*:\/\//, "", v); sub(/^[^\/?#]*@/, "", v); sub(/[\/?#].*/, "", v); sub(/:[0-9]+$/, "", v); host(v); next }
    if (v ~ /^gke_/) { add(v); n = split(v, p, "_"); add(p[2]); add(p[n]); next }
    if (v ~ /\//) {                              # registry/path/name[:tag]
      sub(/[:@][^\/]*$/, "", v); n = split(v, p, "/")
      if (p[1] ~ /\./) host(p[1]); for (i = 2; i <= n; i++) add(p[i]); next
    }
    add(v)
  }' "$tmp/raw" | sort -u > "$tmp/words"

# Words that turn up in ordinary prose and code everywhere: forbidding them
# would make every commit fail and teach people to ignore the check.
cat > "$tmp/common" <<'W'
admin
api
app
docker-desktop
gcp
gitlab-ci
idc
backend
default
dev
frontend
local
localhost
main
prod
qa
test
uat
web
github.com
ghcr.io
docker.io
open.feishu.cn
open.larksuite.com
larksuite.com
feishu.cn
office.com
webhook.office.com
logic.azure.com
azure.com
powerplatform.com
microsoft.com
W
grep -vE '^[[:space:]]*(#|$)' "$allow" 2>/dev/null | tr 'A-Z' 'a-z' >> "$tmp/common" || :
# Common words that would still say something about the business if this
# public script listed them go in a local file of their own.
grep -vE '^[[:space:]]*(#|$)' hack/internal-data-common.local.txt 2>/dev/null | tr 'A-Z' 'a-z' >> "$tmp/common" || :

# Shorter than three characters, or only digits: too likely to be a word.
# What still holds a ":" after ports and addresses were split off is a
# credential fragment (user:password), and this file is not where those land.
mark=$(printf '\001')
grep -v "^$mark" "$tmp/words" | grep -vxFf "$tmp/common" | awk 'length($0) >= 3 && $0 !~ /^[0-9.]+$/ && $0 !~ /[@:]/' > "$tmp/names" || :
grep "^$mark" "$tmp/words" | cut -c2- > "$tmp/kept" || :
sort -u "$tmp/names" "$tmp/kept" > "$tmp/final"

new=$(wc -l < "$tmp/final" | tr -d ' ')
# grep -c exits 1 when it counts nothing; anything above that is an old list
# that cannot be read, which must not pass for an empty one.
old=0
if [ -e "$out" ]; then
  old=$(grep -cvE '^[[:space:]]*(#|$)' "$out") || [ $? -eq 1 ] || { echo "读不了旧清单 ${out}，不覆盖" >&2; exit 1; }
fi
if [ -z "$accept_shrink" ] && [ $((new * 10)) -lt $((old * 8)) ]; then
  echo "拒绝覆盖：新清单 ${new} 个，旧清单 ${old} 个，少了两成以上。查清原因再跑；确认无误加 --accept-shrink" >&2
  exit 1
fi

# Kept to put back: writing in place truncates first, so a write that fails
# halfway (a full disk) would otherwise leave half a list behind.
[ -f "$out" ] && cat "$out" > "$tmp/old"
{
  echo "# Generated by hack/refresh-internal-denylist.sh on $(date -u +%Y-%m-%dT%H:%MZ). Local only; do not commit."
  echo "# One real value per line; the checks forbid each as a whole word, any case."
  cat "$tmp/final"
} > "$out" || {
  if [ -f "$tmp/old" ]; then
    cat "$tmp/old" > "$out" && echo "写不进 ${out}，已恢复旧清单" >&2 || echo "写不进 ${out}，旧清单也没能恢复" >&2
  else
    echo "写不进 ${out}" >&2
  fi
  exit 1
}
# Written in place, not moved there: the list may be a link into another
# directory, and a rename would replace the link with a file. sh does not stop
# on a failed redirection of a { } block, hence the explicit exit.
# umask only covers a file that did not exist; an old one keeps its mode.
chmod 600 "$out"
echo "写入 ${out}：$(wc -l < "$tmp/final" | tr -d ' ') 个真实值"
