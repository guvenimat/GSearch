package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/guvenimat/GSearch/internal/search"
)

const mapping = `{"mappings":{"properties":{"title":{"type":"text"},"brand":{"type":"keyword"},"price":{"type":"number"}}}}`

func call(t *testing.T, h http.Handler, method, path, body string, wantStatus int) map[string]any {
	t.Helper()
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
	if recorder.Code != wantStatus {
		t.Fatalf("%s %s: status = %d, want %d, body %s", method, path, recorder.Code, wantStatus, recorder.Body)
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("%s %s: response is not JSON: %s", method, path, recorder.Body)
	}
	return response
}

func newServer(t *testing.T) http.Handler {
	t.Helper()
	engine, err := search.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { engine.Close() })
	h := New(engine)
	call(t, h, "PUT", "/products", mapping, 200)
	return h
}

func TestDocumentLifecycle(t *testing.T) {
	h := newServer(t)
	created := call(t, h, "PUT", "/products/_doc/1", `{"title":"a <b> & c"}`, 201)
	if created["result"] != "created" {
		t.Errorf("result = %v", created["result"])
	}
	call(t, h, "PUT", "/products/_doc/1", `{"title":"new"}`, 200)
	got := call(t, h, "GET", "/products/_doc/1", "", 200)
	if got["_source"].(map[string]any)["title"] != "new" {
		t.Errorf("source = %v", got["_source"])
	}
	call(t, h, "DELETE", "/products/_doc/1", "", 200)
	call(t, h, "GET", "/products/_doc/1", "", 404)
	call(t, h, "DELETE", "/products/_doc/1", "", 404)

	generated := call(t, h, "POST", "/products/_doc", `{"title":"auto"}`, 201)
	call(t, h, "GET", "/products/_doc/"+generated["_id"].(string), "", 200)
}

func TestBulkReportsEachItem(t *testing.T) {
	h := newServer(t)
	body := "{\"index\":{\"_id\":\"1\"}}\r\n{\"title\":\"red hat\"}\r\n" +
		"{\"index\":{\"_id\":\"2\"}}\n{\"price\":\"cheap\"}\n" +
		"{\"index\":{}}\n{\"title\":\"red shoe\"}"
	response := call(t, h, "POST", "/products/_bulk", body, 200)
	if response["errors"] != true {
		t.Errorf("errors = %v", response["errors"])
	}
	want := []float64{201, 400, 201}
	items := response["items"].([]any)
	if len(items) != len(want) {
		t.Fatalf("items = %v", items)
	}
	for i, item := range items {
		if got := item.(map[string]any)["index"].(map[string]any)["status"]; got != want[i] {
			t.Errorf("item %d status = %v, want %v", i, got, want[i])
		}
	}
	found := call(t, h, "POST", "/products/_search", `{"query":{"match":{"title":"red"}}}`, 200)
	if total := found["hits"].(map[string]any)["total"]; total != 2.0 {
		t.Errorf("total = %v", total)
	}
}

func TestMalformedBulkIndexesNothing(t *testing.T) {
	h := newServer(t)
	for _, body := range []string{
		"",
		"{\"index\":{\"_id\":\"1\"}}\n{\"title\":\"x\"}\n{\"delete\":{\"_id\":\"1\"}}\n",
		"{\"index\":{\"_id\":\"1\"}}\n{\"title\":\"x\"}\n{\"index\":{}}\n",
	} {
		call(t, h, "POST", "/products/_bulk", body, 400)
	}
	call(t, h, "GET", "/products/_doc/1", "", 404)
}

func TestSearchResponseAndPaging(t *testing.T) {
	h := newServer(t)
	call(t, h, "PUT", "/products/_doc/1", `{"title":"red hat","price":5}`, 201)
	call(t, h, "PUT", "/products/_doc/2", `{"title":"red red hat","price":9}`, 201)
	response := call(t, h, "POST", "/products/_search", `{"query":{"match":{"title":"red"}},"from":1,"size":1}`, 200)
	outer := response["hits"].(map[string]any)
	hits := outer["hits"].([]any)
	if outer["total"] != 2.0 || len(hits) != 1 {
		t.Fatalf("hits = %v", outer)
	}
	hit := hits[0].(map[string]any)
	if hit["_id"] != "1" || hit["_score"].(float64) >= outer["max_score"].(float64) {
		t.Errorf("hit = %v, max_score = %v", hit, outer["max_score"])
	}
}

func TestForceMerge(t *testing.T) {
	h := newServer(t)
	call(t, h, "PUT", "/products/_doc/1", `{"title":"red hat"}`, 201)
	if got := call(t, h, "POST", "/products/_forcemerge", "", 200)["segments"]; got != 1.0 {
		t.Errorf("segments = %v, want 1", got)
	}
	call(t, h, "DELETE", "/products/_doc/1", "", 200)
	if got := call(t, h, "POST", "/products/_forcemerge", "", 200)["segments"]; got != 0.0 {
		t.Errorf("segments = %v, want 0", got)
	}
	call(t, h, "GET", "/products/_forcemerge", "", 405)
	call(t, h, "POST", "/nope/_forcemerge", "", 404)
}

func TestAggregationResponse(t *testing.T) {
	h := newServer(t)
	call(t, h, "PUT", "/products/_doc/1", `{"brand":"Acme","price":10}`, 201)
	call(t, h, "PUT", "/products/_doc/2", `{"brand":"Acme","price":1e308}`, 201)
	call(t, h, "PUT", "/products/_doc/3", `{"brand":"Acme","price":1e308}`, 201)
	call(t, h, "PUT", "/products/_doc/4", `{"brand":"Globex"}`, 201)
	response := call(t, h, "POST", "/products/_search", `{"size":1,"sort":[{"price":"asc"}],
		"aggs":{"brands":{"terms":{"field":"brand"},"aggs":{"price":{"stats":{"field":"price"}}}}}}`, 200)
	got, err := json.Marshal(response["aggregations"])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"brands":{"buckets":[` +
		`{"doc_count":3,"key":"Acme","price":{"avg":null,"count":3,"max":1e+308,"min":10,"sum":null}},` +
		`{"doc_count":1,"key":"Globex","price":{"avg":null,"count":0,"max":null,"min":null,"sum":0}}],` +
		`"sum_other_doc_count":0}}`
	if string(got) != want {
		t.Errorf("aggregations = %s, want %s", got, want)
	}
	hits := response["hits"].(map[string]any)["hits"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["sort"].([]any)[0] != 10.0 {
		t.Errorf("hits = %v", hits)
	}
}

func TestShardedIndex(t *testing.T) {
	h := newServer(t)
	if got := call(t, h, "PUT", "/sharded", `{"settings":{"shards":3},`+mapping[1:], 200)["shards"]; got != 3.0 {
		t.Errorf("shards = %v", got)
	}
	var body strings.Builder
	for i := range 30 {
		fmt.Fprintf(&body, "{\"index\":{\"_id\":\"%d\"}}\n{\"title\":\"red\",\"price\":%d}\n", i, i)
	}
	items := call(t, h, "POST", "/sharded/_bulk", body.String(), 200)["items"].([]any)
	for i, item := range items {
		if got := item.(map[string]any)["index"].(map[string]any)["_id"]; got != fmt.Sprint(i) {
			t.Errorf("item %d has id %v", i, got)
		}
	}
	call(t, h, "GET", "/sharded/_doc/17", "", 200)
	call(t, h, "DELETE", "/sharded/_doc/17", "", 200)
	found := call(t, h, "POST", "/sharded/_search", `{"query":{"match":{"title":"red"}}}`, 200)
	if total := found["hits"].(map[string]any)["total"]; total != 29.0 {
		t.Errorf("total = %v", total)
	}
	reason := call(t, h, "POST", "/sharded/_search", `{"query":{"match":{"nope":"red"}}}`, 400)["error"].(map[string]any)["reason"]
	if strings.Contains(reason.(string), "\n") {
		t.Errorf("error is repeated per shard: %q", reason)
	}
	if got := call(t, h, "POST", "/sharded/_forcemerge", "", 200)["segments"]; got != 3.0 {
		t.Errorf("segments = %v", got)
	}
}

func TestErrors(t *testing.T) {
	h := newServer(t)
	cases := []struct {
		method, path, body string
		status             int
		kind               string
	}{
		{"PUT", "/products", mapping, 409, "index_already_exists"},
		{"PUT", "/Bad", mapping, 400, "invalid_request"},
		{"PUT", "/empty", `{}`, 400, "invalid_request"},
		{"PUT", "/typo", `{"mapping":{}}`, 400, "invalid_request"},
		{"PUT", "/shards", `{"settings":{"shards":0},` + mapping[1:], 400, "invalid_request"},
		{"PUT", "/shards", `{"settings":{"shards":65},` + mapping[1:], 400, "invalid_request"},
		{"POST", "/nope/_search", `{}`, 404, "index_not_found"},
		{"POST", "/products/_search", ``, 400, "invalid_request"},
		{"POST", "/products/_search", `{"query":null}`, 400, "invalid_request"},
		{"POST", "/products/_search", `{"sort":"title"}`, 400, "invalid_request"},
		{"POST", "/products/_search", `{"aggs":{"a":{"terms":{"field":"price"}}}}`, 400, "invalid_request"},
		{"POST", "/products/_search", `{"query":{"bool":{}}} x`, 400, "invalid_request"},
		{"POST", "/products/_search", `{"query":{"bool":{}},"size":10001}`, 400, "invalid_request"},
		{"POST", "/products/_search", strings.Repeat(" ", maxSearchBody+1), 413, "body_too_large"},
		{"POST", "/products/_doc", `{"unknown":1}`, 400, "invalid_request"},
		{"GET", "/products/_doc/9", ``, 404, "document_not_found"},
		{"GET", "/products/_search", ``, 405, "method_not_allowed"},
		{"GET", "/products/_nothing", ``, 404, "route_not_found"},
	}
	for _, c := range cases {
		response := call(t, h, c.method, c.path, c.body, c.status)
		detail := response["error"].(map[string]any)
		if detail["type"] != c.kind || detail["reason"] == "" {
			t.Errorf("%s %s: error = %v, want type %s", c.method, c.path, detail, c.kind)
		}
	}
}

func TestHighlightResponse(t *testing.T) {
	h := newServer(t)
	call(t, h, "PUT", "/products/_doc/1", `{"title":"red shoes"}`, 201)
	call(t, h, "PUT", "/products/_doc/2", `{"brand":"Acme"}`, 201)
	body := `{"query":{"bool":{"should":[{"match_phrase":{"title":"red shoes"}},{"term":{"brand":"Acme"}}]}},"sort":[{"brand":"asc"}],"highlight":{"fields":{"title":{}},"pre_tag":"[","post_tag":"]"}}`
	hits := call(t, h, "POST", "/products/_search", body, 200)["hits"].(map[string]any)["hits"].([]any)
	if len(hits) != 2 {
		t.Fatalf("hits = %v", hits)
	}
	if _, ok := hits[0].(map[string]any)["highlight"]; ok {
		t.Errorf("hit without a match has a highlight: %v", hits[0])
	}
	highlight, _ := hits[1].(map[string]any)["highlight"].(map[string]any)
	if highlight["title"] != "[red shoes]" {
		t.Errorf("highlight = %v", highlight)
	}
	call(t, h, "POST", "/products/_search", `{"highlight":{"fields":{"brand":{}}}}`, 400)
}

func TestAnalyzerInMapping(t *testing.T) {
	h := newServer(t)
	call(t, h, "PUT", "/kitaplar", `{"mappings":{"properties":{"title":{"type":"text","analyzer":"turkish"}}}}`, 200)
	call(t, h, "PUT", "/kitaplar/_doc/1", `{"title":"Eski kitaplar"}`, 201)
	hits := call(t, h, "POST", "/kitaplar/_search", `{"query":{"match":{"title":"KİTABI"}}}`, 200)["hits"].(map[string]any)
	if hits["total"] != 1.0 {
		t.Errorf("hits = %v", hits)
	}
	listed := call(t, h, "GET", "/_indexes", "", 200)["indexes"].([]any)[0].(map[string]any)
	title := listed["mappings"].(map[string]any)["properties"].(map[string]any)["title"].(map[string]any)
	if title["type"] != "text" || title["analyzer"] != "turkish" {
		t.Errorf("title = %v", title)
	}
	call(t, h, "PUT", "/bad", `{"mappings":{"properties":{"title":{"type":"text","analyzer":"klingon"}}}}`, 400)
	call(t, h, "PUT", "/bad", `{"mappings":{"properties":{"title":{"type":"text","boost":2}}}}`, 400)
	call(t, h, "PUT", "/bad", `{"mappings":{"properties":{"title":"text"}}}`, 400)
}
