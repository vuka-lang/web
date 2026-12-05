package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
)

// settingsSection is [server] as a host SDK declares it with the
// production settings (#193).
var settingsSection = map[string]any{
	"section": "server",
	"fields": map[string]any{
		"addr": "string", "workers": "int",
		"trusted_proxies": "[]string", "compression": "any", "max_body": "int",
		"headers.enabled": "bool", "headers.content_type_options": "string", "headers.referrer_policy": "string",
		"headers.frame_options": "string", "headers.csp": "string", "headers.hsts": "duration", "headers.hsts_subdomains": "bool",
		"call_timeout": "duration",
	},
	"from": "the vuka SDK",
}

func getHeaders(t *testing.T, url string, hdr ...string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

var scriptRe = regexp.MustCompile(`<script[^>]* src="(/[^"]+\.js[^"]*)"`)

// runtimeOf is the path of the first script page loads.
func runtimeOf(t *testing.T, page []byte) string {
	t.Helper()
	m := scriptRe.FindSubmatch(page)
	if m == nil {
		t.Fatalf("no script in %s", page)
	}
	return string(m[1])
}

// The settings from the project's vuka.toml and SERVER_* reach the app:
// the headers it sends, HSTS on an HTTPS request from a trusted proxy, no
// compression, and a 413 over max_body.
func TestServerSettings(t *testing.T) {
	addr := freeAddr(t)
	toml := "[server]\naddr = \"" + addr + "\"\ntrusted_proxies = [\"127.0.0.1\", \"::1\"]\n" +
		"[server.headers]\ncsp = \"default-src 'self'\"\nhsts = \"1h\"\nreferrer_policy = \"-\"\n"
	e := startConfigEngine(t, toml, []any{settingsSection}, nil, "SERVER_COMPRESSION=off", "SERVER_MAX_BODY=1000", "PORT=")
	if e.readyErr != nil {
		t.Fatal(e.readyErr)
	}
	defer e.stop(t)
	base := "http://" + addr
	res, page := getHeaders(t, base+"/", "X-Forwarded-Proto", "https", "Accept-Encoding", "gzip, br")
	for k, v := range map[string]string{
		"Content-Security-Policy":   "default-src 'self'",
		"Strict-Transport-Security": "max-age=3600",
		"X-Frame-Options":           "DENY",
		"Referrer-Policy":           "",
		"Content-Encoding":          "",
	} {
		if got := res.Header.Get(k); got != v {
			t.Errorf("%s: %q, not %q", k, got, v)
		}
	}
	// the runtime, fixed content compressed once, sent as it is too
	rt := runtimeOf(t, page)
	if res, body := getHeaders(t, base+rt, "Accept-Encoding", "gzip, br"); res.Header.Get("Content-Encoding") != "" || len(body) < 1024 {
		t.Errorf("the runtime with compression off: %q, %d bytes", res.Header.Get("Content-Encoding"), len(body))
	}
	// a push to the page over its limit
	req, _ := http.NewRequest("POST", base+"/", bytes.NewReader(bytes.Repeat([]byte("a"), 2000)))
	req.Header.Set("Vk-Push", "inc")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pres, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	pres.Body.Close()
	if pres.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a push over max_body: %d", pres.StatusCode)
	}
}

// Without the settings the page is compressed: what SERVER_COMPRESSION=off
// turned off above.
func TestServerSettingsDefaults(t *testing.T) {
	addr := freeAddr(t)
	e := startConfigEngine(t, "[server]\naddr = \""+addr+"\"\n", []any{settingsSection}, nil, "PORT=")
	if e.readyErr != nil {
		t.Fatal(e.readyErr)
	}
	defer e.stop(t)
	res, page := getHeaders(t, "http://"+addr+"/", "X-Forwarded-Proto", "https", "Accept-Encoding", "gzip")
	if res.Header.Get("Strict-Transport-Security") != "" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("defaults: %v", res.Header)
	}
	if res, _ := getHeaders(t, "http://"+addr+runtimeOf(t, page), "Accept-Encoding", "gzip"); res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("the runtime, compressed by default: %v", res.Header)
	}
}

// A setting that can't be served fails ready with the engine's message,
// naming the setting and where it was set; the engine exits 1.
func TestServerSettingsErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		toml string
		env  []string
		want string // with FILE for the project's vuka.toml
	}{
		{"proxies", "[server]\ntrusted_proxies = [\"10.0.0.0/8\", \"lb.internal\"]\n", nil,
			`server.trusted_proxies (FILE:2): "lb.internal" is neither a CIDR nor an address`},
		{"proxies from the environment", "", []string{"SERVER_TRUSTED_PROXIES=10.0.0.0/33"},
			`server.trusted_proxies (SERVER_TRUSTED_PROXIES): "10.0.0.0/33" is neither a CIDR nor an address`},
		{"compression", "", []string{"SERVER_COMPRESSION=12"},
			`server.compression (SERVER_COMPRESSION): a level from 1 (fastest) to 11 (smallest), or "off"`},
		{"compression true", "[server]\ncompression = true\n", nil, `server.compression (FILE:2): a level from 1`},
		{"max_body 0", "[server]\nmax_body = 0\n", nil, `server.max_body is 0 (FILE:2)`},
		{"max_body not a number", "", []string{"SERVER_MAX_BODY=1MB"}, `SERVER_MAX_BODY (server.max_body): not a valid int64`},
		{"headers off and set", "[server.headers]\nenabled = false\ncsp = \"default-src 'self'\"\n", nil,
			`server.headers.enabled is false (FILE:2), and server.headers.csp is set (FILE:3)`},
		{"frame options", "[server.headers]\nframe_options = \"ALLOW-FROM x\"\n", nil,
			`server.headers.frame_options (FILE:2): X-Frame-Options is DENY or SAMEORIGIN`},
		{"hsts", "[server.headers]\nhsts = \"a year\"\n", nil, `server.headers.hsts: not a duration`},
		{"unknown key", "[server]\nmax_bdy = 10\n", nil, `unknown key max_bdy in [server]: did you mean max_body?`},
		{"call_timeout negative", "[server]\ncall_timeout = \"-5s\"\n", nil, `server.call_timeout (FILE:2): a duration, or 0 for none`},
		{"call_timeout not a duration", "", []string{"SERVER_CALL_TIMEOUT=soon"}, `SERVER_CALL_TIMEOUT (server.call_timeout): not a duration`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := startConfigEngine(t, tc.toml, []any{settingsSection}, nil, append(tc.env, "PORT=")...)
			var he *host.Error
			if !errors.As(e.readyErr, &he) || he.Code != "ready_failed" {
				t.Fatalf("ready: %v", e.readyErr)
			}
			want := strings.ReplaceAll(tc.want, "FILE", filepath.Join(e.cmd.Dir, "vuka.toml"))
			if !strings.Contains(he.Message, want) {
				t.Fatalf("%s\nwant %s", he.Message, want)
			}
			if code := e.wait(t); code != 1 {
				t.Fatalf("exit status %d", code)
			}
		})
	}
}
