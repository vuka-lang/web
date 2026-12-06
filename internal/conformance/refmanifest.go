package conformance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/conformance"
	"github.com/vuka-lang/vuka/v2/transpile"
	"github.com/vuka-lang/vuka/v2/transpile/hostir"
)

// The kit's <ui.…> tags compile against the schema of the ui module the
// engine links, as the vuka command's do (cmd/vuka hostkit.go).
func init() {
	if k, err := hostir.DecodeKitSchema(host.KitSchema()); err == nil && transpile.HostKit == nil {
		transpile.HostKit = k
	}
}

// pageFile is the file a page's markup is, as errors name it.
func pageFile(p *conformance.Page) string { return "pages/" + strings.ToLower(p.Name) + ".vuka.html" }

func rawTree(t *hostir.Tree) (json.RawMessage, error) {
	if t == nil {
		return nil, nil
	}
	return hostir.Marshal(t, "")
}

// buildManifest is the app's manifest, as an SDK derives it: the pages'
// declarations beside the IR their markup compiles to.
func buildManifest(app *conformance.App, dir string) (map[string]any, error) {
	for name, body := range app.Files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			return nil, err
		}
	}
	var hctx *transpile.HostContext
	if len(app.Context) > 0 {
		hctx = &transpile.HostContext{State: map[string][]string{}}
		for _, v := range app.Context {
			hctx.Vars = append(hctx.Vars, hostir.ContextVar{Name: v.Name, Fields: v.Fields, Personal: v.Personal})
		}
		for i := range app.Pages {
			p := &app.Pages[i]
			fields := []string{}
			for _, f := range p.Fields {
				fields = append(fields, f.Name)
			}
			hctx.State[pageFile(p)] = fields
		}
	}
	var comps []transpile.HostTemplate
	for _, c := range app.Components {
		comps = append(comps, transpile.HostTemplate{Name: "components/" + c.Name + ".vuka.html", Src: []byte(c.Markup)})
	}
	var pages []transpile.HostTemplate
	for i := range app.Pages {
		p := &app.Pages[i]
		var sigs []string
		for _, f := range p.Fields {
			if f.Kind == "signal" {
				sigs = append(sigs, f.Name)
			}
		}
		pages = append(pages, transpile.HostTemplate{Name: pageFile(p), Src: []byte(p.Markup), Signals: sigs})
	}
	b, err := transpile.EmitHostContextIslands(pages, comps, hctx, nil)
	if err != nil {
		return nil, err
	}
	m := map[string]any{"v": 0, "name": app.Name}
	if app.DB != nil {
		if err := seedDB(dir, app.DB.Seed); err != nil {
			return nil, err
		}
		m["db"] = map[string]any{"dir": dir}
	}
	var routes, components []any
	for i := range app.Pages {
		p := &app.Pages[i]
		ir, err := rawTree(b.Pages[pageFile(p)])
		if err != nil {
			return nil, err
		}
		c, err := componentOf(p, ir)
		if err != nil {
			return nil, err
		}
		components = append(components, c)
		r := map[string]any{"path": p.Path, "component": p.Name}
		if p.Route != "" {
			r["name"] = p.Route
		}
		if len(p.Layouts) > 0 {
			r["layouts"] = p.Layouts
		}
		if len(p.Guards) > 0 {
			r["guards"] = p.Guards
		}
		if p.Cache != nil {
			r["cache"] = p.Cache
		}
		if p.Auth != "" {
			r["auth"] = gate(p.Auth)
		}
		if p.Limit != nil {
			r["limit"] = p.Limit
		}
		routes = append(routes, r)
	}
	m["routes"], m["components"] = routes, components
	if len(b.Components) > 0 {
		raw, err := hostir.MarshalComponents(b.Components, "")
		if err != nil {
			return nil, err
		}
		m["templates"] = json.RawMessage(raw)
	}
	var layouts []any
	for _, l := range app.Layouts {
		t, err := transpile.EmitLayoutIRContext("layouts/"+l.Name+".vuka.html", []byte(l.Markup), hctx)
		if err != nil {
			return nil, err
		}
		ir, err := rawTree(t)
		if err != nil {
			return nil, err
		}
		layouts = append(layouts, map[string]any{"name": l.Name, "ir": ir})
	}
	if layouts != nil {
		m["layouts"] = layouts
	}
	if app.Head != "" {
		doc, err := transpile.EmitHeadIR("layouts/head.vuka.html", []byte(app.Head))
		if err != nil {
			return nil, err
		}
		raw, err := hostir.MarshalDocument(doc, "")
		if err != nil {
			return nil, err
		}
		var d map[string]any
		json.Unmarshal(raw, &d)
		for k, v := range d {
			m[k] = v
		}
	}
	var errs []any
	for _, key := range sortedKeys(app.Errors) {
		file := "errors/" + key + ".vuka.html"
		eb, err := transpile.EmitHostContextIslands([]transpile.HostTemplate{{Name: file, Src: []byte(app.Errors[key])}}, comps, nil, nil)
		if err != nil {
			return nil, err
		}
		ir, err := rawTree(eb.Pages[file])
		if err != nil {
			return nil, err
		}
		e := map[string]any{"ir": ir}
		if key != "default" {
			n, err := strconv.Atoi(key)
			if err != nil {
				return nil, fmt.Errorf("error page %q: a status or default", key)
			}
			e["status"] = n
		}
		errs = append(errs, e)
	}
	if errs != nil {
		m["errors"] = errs
	}
	var eps []any
	for _, ep := range app.Endpoints {
		e := map[string]any{"method": ep.Method, "path": ep.Path}
		if len(ep.Params) > 0 {
			e["params"] = ep.Params
		}
		if ep.Cache != nil {
			e["cache"] = ep.Cache
		}
		if ep.Auth != "" {
			e["auth"] = gate(ep.Auth)
		}
		if ep.Limit != nil {
			e["limit"] = ep.Limit
		}
		eps = append(eps, e)
	}
	if eps != nil {
		m["endpoints"] = eps
	}
	if len(app.Context) > 0 {
		var vars []any
		for _, v := range app.Context {
			x := map[string]any{"name": v.Name, "fields": v.Fields}
			if v.Personal {
				x["personal"] = true
			}
			vars = append(vars, x)
		}
		m["context"] = vars
	}
	if len(app.Crons) > 0 {
		var crons []any
		for _, c := range app.Crons {
			crons = append(crons, map[string]any{"name": c.Name, "spec": c.Spec})
		}
		m["crons"] = crons
	}
	if len(app.Jobs) > 0 {
		var jobs []any
		for _, j := range app.Jobs {
			jb := map[string]any{"name": j.Name}
			if j.Queue != "" {
				jb["queue"] = j.Queue
			}
			if j.Retries != 0 {
				jb["retries"] = j.Retries
			}
			if j.Timeout != 0 {
				jb["timeout"] = j.Timeout
			}
			if j.Unique != 0 {
				jb["unique"] = j.Unique
			}
			jobs = append(jobs, jb)
		}
		m["jobs"] = jobs
	}
	cfg := app.Config
	if app.DB != nil {
		cfg = append(append([]conformance.ConfigSection{}, cfg...), conformance.ConfigSection{
			Section: "db", Fields: map[string]string{"url": "string"}, Defaults: map[string]any{"url": "sqlite:///app.db"}})
	}
	if len(cfg) > 0 {
		m["config"] = cfg
	}
	if _, ok := app.Files["vuka.toml"]; ok {
		m["config_file"] = filepath.Join(dir, "vuka.toml")
	}
	if len(app.API) > 0 {
		m["api"] = app.API // the manifest's api, as given
	}
	if len(app.Raw) > 0 {
		m["raw"] = rawPrefixes(app.Raw) // refstream.go
	}
	if app.Users != nil {
		id := map[string]any{}
		for k, v := range app.Identity {
			id[k] = v
		}
		m["identity"] = id
	}
	return m, nil
}

// gate is a route's or an endpoint's auth: "user", "perm:<p>".
func gate(s string) map[string]any {
	if p, ok := strings.CutPrefix(s, "perm:"); ok {
		return map[string]any{"requires": []string{p}}
	}
	return map[string]any{"require": "user"}
}

// componentOf is a page's component declaration.
func componentOf(p *conformance.Page, ir json.RawMessage) (map[string]any, error) {
	state := map[string]any{}
	deferred := map[string]any{}
	for _, f := range p.Fields {
		d := map[string]any{"kind": f.Kind}
		switch f.Kind {
		case "signal":
			if f.Default != nil {
				d["initial"] = f.Default
			}
		case "stream":
			key := f.Key
			if key == "" {
				key = "id"
			}
			d["key"] = []string{key}
		case "presence":
			d["topic"] = map[string]any{"path": []string{f.Topic}}
		case "upload":
			if f.Accept != "" {
				d["accept"] = f.Accept
			}
			if f.MaxSize > 0 {
				d["max_size"] = f.MaxSize
			}
			if f.MaxEntries > 0 {
				d["max_entries"] = f.MaxEntries
			}
		}
		if f.URL {
			d["url"] = f.Name
		}
		if f.Bind != nil {
			d["bind"] = map[string]any{"debounce": *f.Bind}
		}
		if f.Defer != "" {
			g, _ := deferred[f.Defer].(map[string]any)
			if g == nil {
				g = map[string]any{"fields": []string{}}
				if f.When != "" {
					g["when"] = f.When
				}
				deferred[f.Defer] = g
			}
			g["fields"] = append(g["fields"].([]string), f.Name)
		}
		state[f.Name] = d
	}
	events := []string{}
	for _, e := range p.Events {
		events = append(events, e.Name)
	}
	c := map[string]any{"name": p.Name, "ir": ir, "state": state, "events": events}
	var reads []any
	for _, f := range p.Fields {
		if f.Query == nil {
			continue
		}
		params, err := sqlParams(f.Query.SQL, false, f.Query.Params)
		if err != nil {
			return nil, fmt.Errorf("page %s: field %s: %v", p.Name, f.Name, err)
		}
		rd := map[string]any{"name": f.Name, "sql": f.Query.SQL, "into": f.Name, "where": pageFile(p)}
		if f.Query.One {
			rd["one"] = true
		}
		if params != nil {
			rd["params"] = params
		}
		reads = append(reads, rd)
	}
	if reads != nil {
		c["reads"] = reads
	}
	var writes []any
	for _, w := range p.Writes {
		params, err := sqlParams(w.SQL, true, w.Params)
		if err != nil {
			return nil, fmt.Errorf("page %s: write %s: %v", p.Name, w.Name, err)
		}
		wd := map[string]any{"name": w.Name, "sql": w.SQL, "where": pageFile(p)}
		if params != nil {
			wd["params"] = params
		}
		if len(w.Reread) > 0 {
			wd["reread"] = w.Reread
		}
		writes = append(writes, wd)
	}
	if writes != nil {
		c["writes"] = writes
	}
	if p.Key != nil {
		c["key"] = map[string]any{"const": *p.Key}
	}
	if len(deferred) > 0 {
		c["deferred"] = deferred
	}
	if p.OnChange != nil {
		c["on_change"] = true
	}
	if p.Title != "" {
		t, err := transpile.EmitTextIR(p.Title)
		if err != nil {
			return nil, err
		}
		c["title"] = t
	}
	if len(p.Crumbs) > 0 {
		var crumbs []any
		for _, cr := range p.Crumbs {
			l, err := transpile.EmitTextIR(cr.Label)
			if err != nil {
				return nil, err
			}
			x := map[string]any{"label": l}
			if cr.Href != "" {
				h, err := transpile.EmitTextIR(cr.Href)
				if err != nil {
					return nil, err
				}
				x["href"] = h
			}
			crumbs = append(crumbs, x)
		}
		c["crumbs"] = crumbs
	}
	return c, nil
}
