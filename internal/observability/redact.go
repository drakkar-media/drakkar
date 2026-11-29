package observability

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"regexp"
	"strings"
)

// sensitiveQueryParams lists query-string keys (lower-cased, with '-' and '_'
// stripped) whose values are credentials and must never reach a log line.
var sensitiveQueryParams = map[string]struct{}{
	"apikey":      {},
	"key":         {},
	"token":       {},
	"accesstoken": {},
	"xplextoken":  {},
	"password":    {},
	"pass":        {},
	"secret":      {},
	"auth":        {},
	"r":           {}, // NZBHydra2 / newznab RSS-key alias
}

// RedactURL returns rawURL with credential-bearing query parameters
// (apikey, api_key, token, key, X-Plex-Token, ...) and any userinfo password
// replaced by "REDACTED", so indexer/NZB URLs can be logged safely. When the
// URL cannot be parsed the whole query string is dropped instead.
func RedactURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		if i := strings.IndexAny(rawURL, "?#"); i >= 0 {
			return rawURL[:i]
		}
		return rawURL
	}
	if u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword {
			u.User = url.UserPassword(u.User.Username(), "REDACTED")
		}
	}
	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			u.RawQuery = ""
		} else {
			changed := false
			for k := range q {
				norm := strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(k))
				if _, ok := sensitiveQueryParams[norm]; ok {
					q[k] = []string{"REDACTED"}
					changed = true
				}
			}
			if changed {
				u.RawQuery = q.Encode()
			}
		}
	}
	return u.String()
}

// RedactURLError strips credentials from the URL embedded in a *url.Error
// (what http.Client.Do returns), whose Error() text otherwise carries the
// full request URL -- apikey included -- into logs and API error responses.
// Other errors are returned unchanged.
func RedactURLError(err error) error {
	var uerr *url.Error
	if err == nil || !errors.As(err, &uerr) {
		return err
	}
	redacted := RedactURL(uerr.URL)
	if redacted == uerr.URL {
		return err
	}
	if uerr == err {
		return &url.Error{Op: uerr.Op, URL: redacted, Err: uerr.Err}
	}
	// Wrapped deeper: keep the chain intact but present a safe message.
	return redactedError{msg: strings.ReplaceAll(err.Error(), uerr.URL, redacted), err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e redactedError) Error() string { return e.msg }
func (e redactedError) Unwrap() error { return e.err }

// secretInLogLine matches a credential-bearing query parameter inside any
// URL that ends up in a log line, including JSON-escaped "&" (&).
var secretInLogLine = regexp.MustCompile(`(?i)((?:[?&]|\\u0026)(?:api[_-]?key|apikey|token|access[_-]?token|x-plex-token|password|pass|secret|auth|r)=)[^&\s"'\\]+`)

// RedactLogLine replaces credential values in any URL query inside line.
// It is the safety net behind the per-call-site RedactURL: a raw URL in an
// error (e.g. `Get "https://indexer/api?apikey=..."`) used to reach the log
// whenever a call site forgot to redact it.
func RedactLogLine(line []byte) []byte {
	if !bytes.Contains(line, []byte("=")) {
		return line
	}
	return secretInLogLine.ReplaceAll(line, []byte("${1}REDACTED"))
}

// RedactingWriter wraps w so every log line written through it is passed
// through RedactLogLine first.
type RedactingWriter struct{ W io.Writer }

func (r RedactingWriter) Write(p []byte) (int, error) {
	if _, err := r.W.Write(RedactLogLine(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}
