// Package errtext decides how much of an error leaves the server. Records,
// API answers and notifications get Public; the log gets Secrets.
package errtext

import (
	"net"
	"regexp"
	"strings"
	"unicode"

	"go.uber.org/zap"
)

// MaxRunes bounds an error outside the log, the ellipsis included. Upstreams
// answer with whole HTML pages and stack dumps; the first lines name the
// problem, and the rest only grows the release row, the audit record and the
// message in the channel. The log keeps all of it.
const MaxRunes = 800

const (
	address = "[address]"
	secret  = "[redacted]"
)

// Public is s for people: no addresses, no credentials, at most MaxRunes.
// Records and channels outlive and out-travel the access that produced them,
// so where Tide's upstreams live is not theirs to carry. Applying it twice
// changes nothing.
func Public(s string) string {
	s = hideAddresses(Secrets(s))
	// Last, so that a cut never leaves half an address unrecognised.
	if r := []rune(s); len(r) > MaxRunes {
		s = string(r[:MaxRunes-1]) + "…"
	}
	return s
}

// Recorded returns the public form of s and, when that says less than s did,
// logs the rest under ids, which must name the record it goes into: they are
// how somebody reading the record finds the log line.
func Recorded(s string, ids ...zap.Field) string {
	out := Public(s)
	if out != s {
		zap.L().Warn("full error text", append(ids, zap.String("error", Secrets(s)))...)
	}
	return out
}

var (
	pemKey   = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	userinfo = regexp.MustCompile(`(://)[^\s/@"'<>]+@`)
	// To the end of the line: a header's value has spaces and commas in it.
	header = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization|(?:set-)?cookie|x-[a-z-]*(?:token|key|auth))(\\?["']?\s*[:=]\s*)[^\r\n]+`)
	scheme = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)([a-z0-9._~+/=-]{8,})`)
	pair   = regexp.MustCompile(`(?i)((?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential)s?\\?["']?\s*[=:：]\s*)` +
		`(\\?"(?:[^"\\]|\\.)*"?|'[^']*'?|[^\s,;&"'})]+)`)
	jwt    = regexp.MustCompile(`\beyJ[\w-]{5,}\.[\w-]+(?:\.[\w-]*)?`)
	issued = regexp.MustCompile(`\b(?:gl[a-z]{2,5}-|gh[pousr]_|github_pat_|xox[a-z]-|tide_ci_|AKIA|ASIA)[\w-]{8,}|\b(?:bot)?\d{8,12}:[\w-]{30,}`)
	opaque = regexp.MustCompile(`[A-Za-z0-9_+=-]{32,}`)
)

// Secrets is s without credentials, the form that may go to the log. An
// upstream may quote back the request it refused.
func Secrets(s string) string {
	s = pemKey.ReplaceAllString(s, secret)
	s = userinfo.ReplaceAllString(s, "${1}"+secret+"@")
	s = header.ReplaceAllString(s, "${1}${2}"+secret)
	s = scheme.ReplaceAllStringFunc(s, func(m string) string {
		g := scheme.FindStringSubmatch(m)
		// "bearer challenge", "basic authentication" are words.
		if len(g[3]) < 20 && !strings.ContainsFunc(g[3], func(r rune) bool { return unicode.IsDigit(r) || unicode.IsUpper(r) || r == '=' }) {
			return m
		}
		return g[1] + g[2] + secret
	})
	s = pair.ReplaceAllString(s, "${1}"+secret)
	s = jwt.ReplaceAllString(s, secret)
	s = issued.ReplaceAllString(s, secret)
	return opaque.ReplaceAllStringFunc(s, func(m string) string {
		// Digests and commits are long too, but lower-case hex; a digest is
		// what somebody compares, so only a mixed run counts as a token.
		if strings.ContainsFunc(m, unicode.IsUpper) && strings.ContainsFunc(m, unicode.IsLower) && strings.ContainsFunc(m, unicode.IsDigit) {
			return secret
		}
		return m
	})
}

var (
	link   = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://(?:\[[0-9a-f:.%]*\])?[^\s"'<>\\，；。）]*`)
	lookup = regexp.MustCompile(`(?i)\b(lookup )[^\s:]+(?: on \S*[^\s:])?(:)`)
	dial   = regexp.MustCompile(`(?i)\b(dial (?:tcp|udp)[46]? )[^\s:]+(:\d+)`)
	hostKV = regexp.MustCompile(`(?i)\b(host=)\S+`)
	ipv4   = regexp.MustCompile(`\b((?:\d{1,3}\.){3}\d{1,3})(?::\d{1,5})?\b`)
	ipv6   = regexp.MustCompile(`\[?([0-9a-fA-F]{0,4}(?::[0-9a-fA-F]{0,4}){2,7})(?:%\w+)?(?:\](?::\d{1,5})?)?`)
	host   = regexp.MustCompile(`(?i)\b((?:[a-z0-9_][a-z0-9_-]{0,62}\.)+(?:[a-z]{2,63}|xn--[a-z0-9-]+))\b(:\d{1,5}\b)?`)

	version    = regexp.MustCompile(`^v?\d+\.\d+`)
	apiVersion = regexp.MustCompile(`^v\d+(?:(?:alpha|beta)\d+)?$`)
	ulid       = regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{26}$`)
)

func hideAddresses(s string) string {
	s = link.ReplaceAllStringFunc(s, func(m string) string {
		// The whole of it, path and query too: they name applications and
		// namespaces. Punctuation that belongs to the sentence stays.
		return address + m[len(strings.TrimRight(m, ".,;:!?)]}")):]
	})
	s = lookup.ReplaceAllString(s, "${1}"+address+"${2}")
	s = dial.ReplaceAllString(s, "${1}"+address)
	s = hostKV.ReplaceAllString(s, "${1}"+address)
	s = ipv4.ReplaceAllStringFunc(s, func(m string) string {
		if net.ParseIP(ipv4.FindStringSubmatch(m)[1]) == nil {
			return m
		}
		return address
	})
	s = ipv6.ReplaceAllStringFunc(s, func(m string) string {
		// Clock times and "a::" fragments have the shape but do not parse.
		// The sentence's own colon after the address is not part of it.
		ip := ipv6.FindStringSubmatch(m)[1]
		if net.ParseIP(ip) != nil {
			return address
		}
		if short, ok := strings.CutSuffix(ip, ":"); ok && net.ParseIP(short) != nil {
			return address + ":"
		}
		return m
	})
	return host.ReplaceAllStringFunc(s, func(m string) string {
		g := host.FindStringSubmatch(m)
		if !isHost(g[1], g[2] != "") {
			return m
		}
		return address
	})
}

func set(words string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}
	return out
}

var (
	// Endings that make even a two-part name a host.
	domains = set(`com net org io dev app cloud cn hk tw sg jp kr uk us eu de fr ai co me info biz xyz tech site online top vip cc tv in
		test example invalid local localhost localdomain internal intranet lan corp home private svc cluster arpa`)
	files = set(`yaml yml json go txt toml tpl tmpl js ts tsx log lock mod sum xml properties conf cfg ini env git tar gz tgz html css sql java proto`)
	// Also countries' domains, so only a two-part name is taken for a file.
	scripts = set(`sh md py rs`)
	fields  = set(`spec metadata status data template containers annotations labels`)
	groups  = []string{"k8s.io", "kubernetes.io", "argoproj.io", "akuity.io", "cert-manager.io", "istio.io"}
)

// isHost tells a host from the other dotted names an upstream's error is full
// of: versions, files, field paths, API groups, promotion names. In doubt it
// is a host: a word too few can be looked up in the log.
func isHost(name string, port bool) bool {
	labels := strings.Split(name, ".")
	last := labels[len(labels)-1]
	known := domains[strings.ToLower(last)]
	if version.MatchString(name) || files[last] || len(labels) == 2 && scripts[last] {
		return false
	}
	if !port {
		for _, g := range groups {
			if name == g || strings.HasSuffix(name, "."+g) {
				return false
			}
		}
	}
	if known || port {
		return true
	}
	if len(labels) == 2 || strings.ContainsFunc(last, unicode.IsUpper) {
		return false
	}
	for _, l := range labels {
		if fields[l] || apiVersion.MatchString(l) || ulid.MatchString(l) {
			return false
		}
	}
	return true
}
