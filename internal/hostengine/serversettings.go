package hostengine

import (
	"fmt"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/config"
)

// The production settings of a host app (#193): what a Go app sets with
// web.TrustedProxies, web.Headers / web.NoSecurityHeaders,
// web.Compression and web.MaxRequestBody, a host app sets in [server]
// (declared by its SDK beside addr, read here) or with the engine's
// flags, a flag over the table. Each becomes that option of the app, so
// the mechanism is the Go app's: ClientIP — which the login throttle and
// the live socket's per-address cap count by — reads X-Forwarded-For only
// from a trusted proxy, an HTTPS request is told by its X-Forwarded-Proto
// (HSTS), and a body over its limit is a 413. Uploads keep their fields'
// own limits, as a Go app's do; an endpoint's body stays within
// host.MaxEndpointBody whatever max_body allows.

// The keys, under server.
const (
	keyTrustedProxies = "server.trusted_proxies"
	keyCompression    = "server.compression"
	keyMaxBody        = "server.max_body"
	keyHeaders        = "server.headers"
)

// serverOptions are the app's options of its production settings: cfg's
// (the flags) where set, else, for an app reading configuration, its
// [server] table's. Nothing set is the Go app's defaults: no trusted
// proxy, the security headers, compression at web.DefaultCompression,
// bodies up to 32 MiB.
func serverOptions(cfg Config, hosted bool) ([]web.Option, error) {
	var opts []web.Option
	proxies := cfg.TrustedProxies
	if proxies == nil && hosted {
		v, _, err := setting(keyTrustedProxies, reflect.TypeFor[[]string]())
		if err != nil {
			return nil, err
		}
		proxies, _ = v.([]string)
	}
	proxies = trimmed(proxies)
	if len(proxies) > 0 {
		if err := checkProxies(proxies, settingFrom(keyTrustedProxies, cfg.TrustedProxies != nil, "--trusted-proxies")); err != nil {
			return nil, err
		}
		opts = append(opts, web.TrustedProxies(proxies...))
	}

	level, err := compressionLevel(cfg, hosted)
	if err != nil {
		return nil, err
	}
	if level != web.DefaultCompression {
		opts = append(opts, web.Compression(level))
	}

	maxBody := cfg.MaxBody
	if maxBody == 0 && hosted {
		v, ok, err := setting(keyMaxBody, reflect.TypeFor[int64]())
		if err != nil {
			return nil, err
		}
		if ok {
			if maxBody = v.(int64); maxBody == 0 {
				return nil, fmt.Errorf("%s is 0 (%s): the largest request body in bytes, or negative for no limit; leave it out for the default, 32 MiB", keyMaxBody, settingFrom(keyMaxBody, false, ""))
			}
		}
	}
	if maxBody != 0 {
		opts = append(opts, web.MaxRequestBody(maxBody))
	}

	hs, err := headerOptions(cfg, hosted)
	if err != nil {
		return nil, err
	}
	return append(opts, hs...), nil
}

// trimmed is ps without blanks around or between its entries.
func trimmed(ps []string) []string {
	var out []string
	for _, p := range ps {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// checkProxies refuses an entry that is neither a CIDR nor an address,
// naming the setting from where.
func checkProxies(proxies []string, where string) error {
	for _, p := range proxies {
		if _, err := netip.ParsePrefix(p); err == nil {
			continue
		}
		if _, err := netip.ParseAddr(p); err == nil {
			continue
		}
		return fmt.Errorf("%s (%s): %q is neither a CIDR nor an address: give the proxies in front of the app as CIDRs (10.0.0.0/8) or addresses (10.1.2.3)", keyTrustedProxies, where, p)
	}
	return nil
}

// compressionLevel is the app's compression: --compression, else
// server.compression — a level, 1 (fastest) to 11 (smallest), or "off"
// (false too) for an app behind a proxy that compresses.
func compressionLevel(cfg Config, hosted bool) (web.CompressionLevel, error) {
	var v any = cfg.Compression
	where := "--compression"
	if cfg.Compression == "" {
		if !hosted {
			return web.DefaultCompression, nil
		}
		raw, ok, err := setting(keyCompression, reflect.TypeFor[any]())
		if err != nil || !ok {
			return web.DefaultCompression, err
		}
		v, where = raw, settingFrom(keyCompression, false, "")
	}
	bad := func() (web.CompressionLevel, error) {
		return 0, fmt.Errorf("%s (%s): a level from 1 (fastest) to 11 (smallest), or \"off\" for no compression", keyCompression, where)
	}
	var n int64
	switch x := v.(type) {
	case bool:
		if x {
			return bad()
		}
		return web.Off, nil
	case string:
		s := strings.TrimSpace(x)
		if strings.EqualFold(s, "off") || strings.EqualFold(s, "false") {
			return web.Off, nil
		}
		var err error
		if n, err = strconv.ParseInt(s, 10, 64); err != nil {
			return bad()
		}
	case int64:
		n = x
	case int:
		n = int64(x)
	case float64:
		if x != float64(int64(x)) {
			return bad()
		}
		n = int64(x)
	default:
		return bad()
	}
	if n < 1 || n > int64(web.BestCompression) {
		return bad()
	}
	return web.CompressionLevel(n), nil
}

// headerOptions are the security headers' options: --no-security-headers
// or cfg.Headers, else [server.headers] — enabled = false turns them off
// (web.NoSecurityHeaders); its other keys are web.SecurityHeaders' fields,
// "-" (a negative hsts) leaving one out.
func headerOptions(cfg Config, hosted bool) ([]web.Option, error) {
	if cfg.NoSecurityHeaders {
		return []web.Option{web.NoSecurityHeaders()}, nil
	}
	if cfg.Headers != nil {
		if err := checkHeaders(*cfg.Headers, func(k string) string { return keyHeaders + "." + k + " (Config.Headers)" }); err != nil {
			return nil, err
		}
		return []web.Option{web.Headers(*cfg.Headers)}, nil
	}
	if !hosted {
		return nil, nil
	}
	enabled, enabledSet, err := configBool(keyHeaders + ".enabled")
	if err != nil {
		return nil, err
	}
	var h web.SecurityHeaders
	var set []string
	str := func(k string, dst *string) error {
		v, ok, err := setting(keyHeaders+"."+k, reflect.TypeFor[string]())
		if err != nil || !ok {
			return err
		}
		*dst, set = v.(string), append(set, k)
		return nil
	}
	for _, f := range []struct {
		k   string
		dst *string
	}{{"content_type_options", &h.ContentTypeOptions}, {"referrer_policy", &h.ReferrerPolicy}, {"frame_options", &h.FrameOptions}, {"csp", &h.CSP}} {
		if err := str(f.k, f.dst); err != nil {
			return nil, err
		}
	}
	if v, ok, err := setting(keyHeaders+".hsts", reflect.TypeFor[time.Duration]()); err != nil {
		return nil, err
	} else if ok {
		h.HSTS, set = v.(time.Duration), append(set, "hsts")
	}
	if v, ok, err := configBool(keyHeaders + ".hsts_subdomains"); err != nil {
		return nil, err
	} else if ok {
		h.HSTSSubdomains, set = v, append(set, "hsts_subdomains")
	}
	if enabledSet && !enabled {
		if len(set) > 0 {
			return nil, fmt.Errorf("%s.enabled is false (%s), and %s.%s is set (%s): the security headers are off, so nothing would send it — remove one", keyHeaders, settingFrom(keyHeaders+".enabled", false, ""), keyHeaders, set[0], settingFrom(keyHeaders+"."+set[0], false, ""))
		}
		return []web.Option{web.NoSecurityHeaders()}, nil
	}
	if len(set) == 0 {
		return nil, nil
	}
	if err := checkHeaders(h, func(k string) string {
		return keyHeaders + "." + k + " (" + settingFrom(keyHeaders+"."+k, false, "") + ")"
	}); err != nil {
		return nil, err
	}
	return []web.Option{web.Headers(h)}, nil
}

// checkHeaders refuses a header value a response can't carry, and a frame
// option browsers don't know; at names a key.
func checkHeaders(h web.SecurityHeaders, at func(key string) string) error {
	for _, f := range []struct{ k, v string }{
		{"content_type_options", h.ContentTypeOptions}, {"referrer_policy", h.ReferrerPolicy},
		{"frame_options", h.FrameOptions}, {"csp", h.CSP},
	} {
		if strings.ContainsFunc(f.v, func(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f }) {
			return fmt.Errorf("%s: a control character in a header's value", at(f.k))
		}
	}
	switch strings.ToUpper(h.FrameOptions) {
	case "", "DENY", "SAMEORIGIN", "-":
	default:
		return fmt.Errorf("%s: X-Frame-Options is DENY or SAMEORIGIN, or \"-\" to leave it out", at("frame_options"))
	}
	return nil
}

// setting is key's value as a t, and whether it is set: by a layer, or by
// a default its declaration gives — the zero value an SDK's field without
// a default resolves to is unset, the Go app's default applying.
func setting(key string, t reflect.Type) (any, bool, error) {
	v, ok := config.Lookup(key)
	if !ok || v.Layer == config.Default && (v.Value == nil || reflect.ValueOf(v.Value).IsZero()) {
		return nil, false, nil
	}
	return config.GetAs(key, t)
}

func configBool(key string) (bool, bool, error) {
	v, ok, err := setting(key, reflect.TypeFor[bool]())
	if err != nil || !ok {
		return false, ok, err
	}
	return v.(bool), true, nil
}

// settingFrom is where a setting came from, for its error: the flag when
// it is, else where the configuration's layer set it.
func settingFrom(key string, flag bool, flagName string) string {
	if flag {
		return flagName
	}
	if v, ok := config.Lookup(key); ok && v.Source != "" {
		return v.Source
	}
	return key
}
