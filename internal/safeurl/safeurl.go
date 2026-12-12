// Package safeurl renders URLs for logs, error messages and stored fetch
// errors without their credentials or query values.
package safeurl

import (
	"net/url"
	"strings"
)

// Placeholder replaces the whole userinfo of a URL.
const Placeholder = "xxxxx"

// Invalid stands for a string that does not parse as a URL.
const Invalid = "(invalid URL)"

// Redacted returns u as a string with its userinfo, user name and password
// alike, replaced by Placeholder: a feed URL's user name can be a token on
// its own (https://token@host/feed, sent as Basic auth), which
// url.URL.Redacted would keep. The value of every query parameter is
// replaced too, its name kept, since private feeds often carry their token
// there; the public identifiers of YouTube's URLs (publicParams) stay. An
// opaque URL ("https:token@host/feed") is shown as its scheme and
// Placeholder, since its opaque part may hold credentials. A token in the
// path cannot be told apart and is shown. u itself is not changed; nil
// gives "".
func Redacted(u *url.URL) string {
	if u == nil {
		return ""
	}
	if u.Opaque != "" {
		return u.Scheme + ":" + Placeholder
	}
	if u.User == nil && u.RawQuery == "" {
		return u.String()
	}
	c := *u
	if c.User != nil {
		c.User = url.User(Placeholder)
	}
	c.RawQuery = redactQuery(c.RawQuery)
	return c.String()
}

// publicParams are query parameters whose values identify public YouTube
// channels, playlists and videos, kept readable in logs.
var publicParams = map[string]bool{"channel_id": true, "playlist_id": true, "v": true, "list": true}

// redactQuery replaces each parameter's value in a raw query with
// Placeholder, keeping its name; a part without "=" may be a token on its
// own and is replaced whole. Empty values stay empty.
func redactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "&")
	for i, p := range parts {
		name, value, hasValue := strings.Cut(p, "=")
		switch {
		case p == "":
		case !hasValue:
			parts[i] = Placeholder
		case value != "" && !publicParams[name]:
			parts[i] = name + "=" + Placeholder
		}
	}
	return strings.Join(parts, "&")
}

// String parses raw and returns it Redacted, or Invalid when it does not
// parse (the string itself may then hold credentials).
func String(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return Invalid
	}
	return Redacted(u)
}
