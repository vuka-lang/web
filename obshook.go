package web

import "github.com/vuka-lang/web/v2/internal/obshook"

func init() {
	obshook.Broadcast = func(app any) obshook.Broadcasts {
		h := app.(*App).hub
		return obshook.Broadcasts{Published: h.published.Load(), Delivered: h.delivered.Load()}
	}
}
