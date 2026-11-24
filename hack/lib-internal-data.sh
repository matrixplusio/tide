# Shared by every check that keeps one environment's data out of this public
# repository: the commit and push hooks, CI and the audit of what GitHub
# serves. One copy of the rules, so the four cannot disagree about what is a
# hit. Source it; it defines functions and touches nothing.
#
# Three inputs, all under hack/:
#   internal-data-patterns.txt          generic rules, public: <name>|<ERE>
#   internal-data-patterns.local.txt    rules naming this environment, local
#   internal-data-denylist.local.txt    real values, one per line, matched as
#                                       whole words regardless of case — made
#                                       by refresh-internal-denylist.sh from
#                                       where the values actually live
#   internal-data-allow.txt             words that look like a hit and are not
#
# The local files are not in the repository (a list of what you hide is
# itself worth hiding); CI and a fresh clone run with the generic rules only.

# leak_local_ready <hack dir>: both local files are there and hold rules.
# leak_setup treats them as optional so CI and a fresh clone can run, which
# means a checkout that lost them still passes every check, only weaker.
# The push hook refuses on this; the commit hooks warn. A denylist of a few
# lines was not generated from an environment, so it does not count either.
LEAK_DENYLIST_MIN=100
leak_local_ready() {
  grep -qvE '^[[:space:]]*(#|$)' "$1/internal-data-patterns.local.txt" 2>/dev/null || return 1
  _n=$(grep -cvE '^[[:space:]]*(#|$)' "$1/internal-data-denylist.local.txt" 2>/dev/null) || return 1
  [ "$_n" -ge "$LEAK_DENYLIST_MIN" ]
}

# Addresses a public repository may show: documentation ranges, loopback,
# link-local, and the bare network addresses of the private ranges. Listed by
# what is allowed, never by what is not: a list of forbidden ranges would
# publish the real ones. A test that needs another fake address adds it to
# internal-data-allow.txt.
LEAK_ADDR_OK='^(127\.|169\.254\.|192\.0\.2\.|198\.51\.100\.|203\.0\.113\.|10\.0\.0\.|0\.0\.0\.0$|255\.255\.255\.255$|172\.16\.0\.0$|192\.168\.0\.0$)'

# leak_setup <hack dir> <scratch dir>: gathers the rule files into the scratch
# dir. Missing local files are not an error.
leak_setup() {
  _h=$1; _t=$2
  cat "$_h/internal-data-patterns.txt" "$_h/internal-data-patterns.local.txt" 2>/dev/null > "$_t/patterns"
  grep -vE '^[[:space:]]*(#|$)' "$_h/internal-data-denylist.local.txt" 2>/dev/null > "$_t/denylist" || : > "$_t/denylist"
  # The local allow list holds what is already public and cannot be taken
  # back, and must not be listed again in a public file to say so.
  cat "$_h/internal-data-allow.txt" "$_h/internal-data-allow.local.txt" 2>/dev/null \
    | grep -vE '^[[:space:]]*(#|$)' | tr 'A-Z' 'a-z' > "$_t/allow" || : > "$_t/allow"
}

# leak_drop_allowed reads "location:matched text" lines on stdin and drops the
# ones whose matched text is a word the allow list vouches for, with nothing
# word-like touching it.
leak_drop_allowed() {
  LC_ALL=C awk -v allowfile="$1/allow" '
    BEGIN { n = 0; while ((getline w < allowfile) > 0) if (w != "") allow[++n] = w }
    function bare(c) { return c ~ /[a-z0-9-]/ }
    {
      m = $0
      sub(/^[^:]*:[0-9]+:/, "", m)
      m = tolower(m)
      for (i = 1; i <= n; i++) {
        p = index(m, allow[i])
        if (p == 0) continue
        before = (p == 1) ? "" : substr(m, p - 1, 1)
        after = substr(m, p + length(allow[i]), 1)
        if (!bare(before) && !bare(after)) next
      }
      print
    }'
}

# leak_report <title> <hits>
leak_report() {
  printf '\n\033[31m✗ %s\033[0m\n' "$1" >&2
  printf '%s\n' "$2" | sed 's/^/    /' >&2
}

# leak_scan <scratch dir> <label> <grep-like command...>
# Runs the command once per rule with the rule's options appended, the way
# grep takes them, and reports what survives the allow list. The command
# must print "location:line:match". Returns 1 when anything was found.
leak_scan() {
  _t=$1; _label=$2; shift 2
  _found=0
  while IFS= read -r _line; do
    case "$_line" in ''|\#*) continue ;; esac
    _name=${_line%%|*}; _re=${_line#*|}
    # A rule that does not compile would otherwise pass silently.
    printf '' | grep -qE "$_re" 2>/dev/null
    if [ $? -gt 1 ]; then
      printf '\033[31m✗ 规则 %s 的正则无法编译\033[0m\n  %s\n' "$_name" "$_re" >&2
      return 2
    fi
    _hits=$("$@" -oE "$_re" 2>/dev/null | leak_drop_allowed "$_t" | head -20)
    [ -n "$_hits" ] || continue
    _found=1
    printf '%s\n' "$_hits" >> "$_t/hits"
    leak_report "$_name$_label" "$_hits"
  done < "$_t/patterns"
  # Dotted quads outside the allowed ranges. Whole runs of digits and dots
  # are taken, so 1.2.3.4.5 is a version and not an address inside one; so
  # is a run right after a letter or digit, or after "<letter>/"
  # (v1.2.3.4, Chrome/152.0.0.0). After "//", ":", "-" or "@" it is an
  # address: https://10.x.x.x is what a kubeconfig holds.
  # The allowed ranges reach awk through the environment: -v would turn "\."
  # into "." and let any character stand in for the dots.
  _hits=$("$@" -oE '([A-Za-z0-9]/|[A-Za-z0-9])?[0-9]+(\.[0-9]+){3,}' 2>/dev/null \
    | LEAK_ADDR_OK="$LEAK_ADDR_OK" awk 'BEGIN { ok = ENVIRON["LEAK_ADDR_OK"] } {
        ip = $0; sub(/^.*:/, "", ip)
        if (ip !~ /^[0-9]/) next
        if (split(ip, p, ".") != 4) next
        for (i = 1; i <= 4; i++) if (length(p[i]) > 3) next
        if (ip !~ ok) print
      }' | leak_drop_allowed "$_t" | head -20)
  if [ -n "$_hits" ]; then
    _found=1
    printf '%s\n' "$_hits" >> "$_t/hits"
    leak_report "白名单之外的 IP 地址（改用 203.0.113.x / 10.0.0.x）$_label" "$_hits"
  fi
  # Real values: fixed strings, whole words, any case. -w treats '-' as a
  # boundary, so a service name is caught inside a longer application name.
  if [ -s "$_t/denylist" ]; then
    _hits=$("$@" -o -i -w -F -f "$_t/denylist" 2>/dev/null | leak_drop_allowed "$_t" | head -20)
    if [ -n "$_hits" ]; then
      _found=1
      printf '%s\n' "$_hits" >> "$_t/hits"
      leak_report "本地清单$_label" "$_hits"
    fi
  fi
  return $_found
}
