package httpapi

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/guvenimat/GSearch/internal/search"
)

func TestUIFiles(t *testing.T) {
	h := newServer(t)
	for path, contentType := range map[string]string{
		"/":                  "text/html",
		"/_ui/app.js":        "text/javascript",
		"/_ui/style.css":     "text/css",
		"/_ui/sample.ndjson": "application/x-ndjson",
	} {
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, httptest.NewRequest("GET", path, nil))
		if recorder.Code != 200 || recorder.Body.Len() == 0 || !strings.HasPrefix(recorder.Header().Get("Content-Type"), contentType) {
			t.Errorf("%s: status = %d, headers = %v", path, recorder.Code, recorder.Header())
		}
		if recorder.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("%s has no content security policy", path)
		}
	}
	call(t, h, "GET", "/_ui/missing.js", "", 404)
	call(t, h, "POST", "/", "", 404)
}

func TestSampleDataLoads(t *testing.T) {
	h := newServer(t)
	sample, err := uiFiles.ReadFile("ui/sample.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	call(t, h, "PUT", "/demo", `{"mappings":{"properties":{"title":{"type":"text"},"description":{"type":"text"},"category":{"type":"keyword"},"brand":{"type":"keyword"},"price":{"type":"number"}}}}`, 200)
	if response := call(t, h, "POST", "/demo/_bulk", string(sample), 200); response["errors"] != false {
		t.Errorf("response = %v", response)
	}
}

func TestListIndexes(t *testing.T) {
	engine, err := search.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { engine.Close() })
	h := New(engine)
	if indexes := call(t, h, "GET", "/_indexes", "", 200)["indexes"].([]any); len(indexes) != 0 {
		t.Errorf("indexes = %v", indexes)
	}
	call(t, h, "PUT", "/products", mapping, 200)
	call(t, h, "PUT", "/archive", `{"settings":{"shards":3},`+mapping[1:], 200)
	call(t, h, "PUT", "/products/_doc/1", `{"title":"a"}`, 201)
	indexes := call(t, h, "GET", "/_indexes", "", 200)["indexes"].([]any)
	if len(indexes) != 2 {
		t.Fatalf("indexes = %v", indexes)
	}
	archive, products := indexes[0].(map[string]any), indexes[1].(map[string]any)
	if archive["name"] != "archive" || archive["shards"] != 3.0 || archive["docs"] != 0.0 {
		t.Errorf("archive = %v", archive)
	}
	properties := products["mappings"].(map[string]any)["properties"].(map[string]any)
	if products["name"] != "products" || products["docs"] != 1.0 || properties["price"].(map[string]any)["type"] != "number" {
		t.Errorf("products = %v", products)
	}
	call(t, h, "POST", "/_indexes", "", 405)
}
