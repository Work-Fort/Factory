// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"io/fs"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Work-Fort/Factory/internal/app"
)

type workingDB struct{}

func (workingDB) Ping(context.Context) error { return nil }

func TestUI(t *testing.T) {
	health := app.NewHealth(workingDB{})
	files := fstest.MapFS{"remoteEntry.js": {Data: []byte("1")}, "assets/a.js": {Data: []byte("2")}}
	for _, c := range []struct {
		ui         fs.FS
		path       string
		code       int
		body, keep string
	}{
		{nil, "/ui/health", 267, `"route":"/factory"`, "no-store"},
		{fstest.MapFS{}, "/ui/health", 267, `"status":"ok"`, "no-store"},
		{nil, "/ui/remoteEntry.js", 404, "not found", "no-store"},
		{files, "/ui/health", 200, `"ui_hash":"` + uiHash(files) + `"`, "no-store"},
		{files, "/ui/health", 200, `"name":"factory","label":"Container Images","route":"/factory"`, "no-store"},
		{files, "/ui/health", 200, `"display":"nav"`, "no-store"},
		{files, "/ui/health", 200, `"icon":"package"`, "no-store"},
		{files, "/ui/health", 200, `"ui":true`, "no-store"},
		{nil, "/ui/health", 267, `"ui":false`, "no-store"},
		{files, "/ui/remoteEntry.js", 200, "1", "no-cache"},
		{files, "/ui/assets/a.js", 200, "2", "public, max-age=31536000, immutable"},
		{files, "/ui/assets/b.js", 404, "not found", "no-store"},
		{files, "/ui/assets/", 404, "not found", "no-store"},
	} {
		api := &API{Health: health, Registry: app.NewRegistry(app.Stores{}, nil, noTokens{}, time.Now), Version: "v1", UI: c.ui}
		api.Metrics = NewMetrics("v1", health, api.Registry)
		w := httptest.NewRecorder()
		api.Server(Listener{}).Handler.ServeHTTP(w, httptest.NewRequest("GET", c.path, nil))
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) || w.Header().Get("Cache-Control") != c.keep {
			t.Errorf("%s: %d %q %s", c.path, w.Code, w.Header().Get("Cache-Control"), w.Body)
		}
	}
	if other := uiHash(fstest.MapFS{"remoteEntry.js": {Data: []byte("1")}}); len(other) != 16 || other == uiHash(files) {
		t.Errorf("hash %q", other)
	}
}
