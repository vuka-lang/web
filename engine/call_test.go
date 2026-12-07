package engine_test

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/engine"
)

// callHost answers the call a template's expression makes: upper-casing
// its argument, and a method step over a result.
type callHost struct{ echoHost }

func (callHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	return host.MountResult{State: map[string]any{"title": "paid"}}, nil
}

func (callHost) Call(ctx context.Context, req host.CallRequest) (host.CallResult, error) {
	switch req.Name {
	case "strings.ToUpper":
		return host.CallResult{Value: strings.ToUpper(req.Args[0].(string))}, nil
	case "app.New":
		v := req.Args[0].(string)
		for _, s := range req.Then {
			v += "|" + s.Name
		}
		return host.CallResult{Value: v}, nil
	}
	return host.CallResult{}, &host.Error{Code: "unknown_function", Message: "no function " + req.Name}
}

// plainHost takes no call.
type plainHost struct{ echoHost }

func (plainHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	return host.MountResult{State: map[string]any{"title": "paid"}}, nil
}

func callPage(t *testing.T, name string, h host.HostBridge) (int, string) {
	t.Helper()
	m := `{"v":0,"name":"app","routes":[{"path":"/","component":"C"}],"components":[{"name":"C","state":{"title":{"kind":"string"}},"events":["Save"],
	  "ir":{"s":["<h1>","</h1>"],"d":[{"t":"expr","x":{"call":"` + name + `","args":[{"p":["title"]}],"then":[{"method":"Format"}]},"esc":"text"}]}}]}`
	e, err := engine.New(context.Background(), engine.Config{Manifest: []byte(m), Host: h, Log: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	srv := httptest.NewServer(e.Handler())
	defer srv.Close()
	res, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res.StatusCode, string(body)
}

func TestCallExpressionRendersTheHostsAnswer(t *testing.T) {
	code, body := callPage(t, "app.New", callHost{})
	if code != 200 || !strings.Contains(body, "paid|Format</h1>") {
		t.Fatalf("%d\n%s", code, body)
	}
}

func TestCallExpressionNeedsAHostTakingIt(t *testing.T) {
	code, body := callPage(t, "app.New", plainHost{})
	if code == 200 || strings.Contains(body, "paid") {
		t.Fatalf("%d\n%s", code, body)
	}
}
