package web

import (
	"net/http"

	"github.com/vuka-lang/web/v2/internal/uploadhook"
)

func init() {
	uploadhook.Set = func(app any, h http.Handler) {
		a := app.(*App)
		a.mutable("upload route")
		a.hostUploads = h
	}
}
