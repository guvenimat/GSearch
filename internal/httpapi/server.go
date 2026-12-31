package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"time"

	"github.com/guvenimat/GSearch/internal/search"
)

const (
	maxBody       = 32 << 20
	maxSearchBody = 1 << 20
	defaultSize   = 10
)

type server struct {
	engine *search.Engine
}

type object map[string]any

func New(engine *search.Engine) http.Handler {
	s := &server{engine: engine}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", uiFile("index.html", "text/html"))
	mux.HandleFunc("GET /_ui/app.js", uiFile("app.js", "text/javascript"))
	mux.HandleFunc("GET /_ui/style.css", uiFile("style.css", "text/css"))
	mux.HandleFunc("GET /_ui/sample.ndjson", uiFile("sample.ndjson", "application/x-ndjson"))
	mux.HandleFunc("GET /_indexes", s.listIndexes)
	mux.HandleFunc("PUT /{index}", s.createIndex)
	mux.HandleFunc("POST /{index}/_doc", s.addDoc)
	mux.HandleFunc("PUT /{index}/_doc/{id}", s.putDoc)
	mux.HandleFunc("GET /{index}/_doc/{id}", s.getDoc)
	mux.HandleFunc("DELETE /{index}/_doc/{id}", s.deleteDoc)
	mux.HandleFunc("POST /{index}/_bulk", s.bulk)
	mux.HandleFunc("POST /{index}/_search", s.search)
	mux.HandleFunc("POST /{index}/_forcemerge", s.forceMerge)
	for path, allow := range map[string]string{
		"/{index}":             "PUT",
		"/{index}/_doc":        "POST",
		"/{index}/_doc/{id}":   "GET, PUT, DELETE",
		"/{index}/_bulk":       "POST",
		"/{index}/_search":     "POST",
		"/{index}/_forcemerge": "POST",
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", allow)
			reason := fmt.Sprintf("method %s is not allowed here, use %s", r.Method, allow)
			writeJSON(w, http.StatusMethodNotAllowed, errorBody(http.StatusMethodNotAllowed, "method_not_allowed", reason))
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, errorBody(http.StatusNotFound, "route_not_found", "no such endpoint: "+r.URL.Path))
	})
	return mux
}

func (s *server) listIndexes(w http.ResponseWriter, r *http.Request) {
	indexes := []object{}
	for _, info := range s.engine.Indexes() {
		properties := object{}
		for name, typ := range info.Mapping {
			properties[name] = object{"type": typ}
		}
		indexes = append(indexes, object{
			"name": info.Name, "docs": info.Docs, "shards": info.Shards,
			"mappings": object{"properties": properties},
		})
	}
	writeJSON(w, http.StatusOK, object{"indexes": indexes})
}

func (s *server) createIndex(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r, maxBody)
	if !ok {
		return
	}
	var request struct {
		Settings struct {
			Shards *int `json:"shards"`
		} `json:"settings"`
		Mappings struct {
			Properties map[string]struct {
				Type search.FieldType `json:"type"`
			} `json:"properties"`
		} `json:"mappings"`
	}
	if err := decodeStrict(body, &request); err != nil {
		writeError(w, err)
		return
	}
	mapping := map[string]search.FieldType{}
	for name, property := range request.Mappings.Properties {
		mapping[name] = property.Type
	}
	name := r.PathValue("index")
	shards := 1
	if request.Settings.Shards != nil {
		shards = *request.Settings.Shards
	}
	if err := s.engine.CreateIndex(name, mapping, shards); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, object{"acknowledged": true, "index": name, "shards": shards})
}

func (s *server) addDoc(w http.ResponseWriter, r *http.Request) {
	s.storeDoc(w, r, "")
}

func (s *server) putDoc(w http.ResponseWriter, r *http.Request) {
	s.storeDoc(w, r, r.PathValue("id"))
}

func (s *server) storeDoc(w http.ResponseWriter, r *http.Request, id string) {
	ix, ok := s.index(w, r)
	if !ok {
		return
	}
	body, ok := readBody(w, r, maxBody)
	if !ok {
		return
	}
	id, created, err := ix.Put(id, body)
	if err != nil {
		writeError(w, err)
		return
	}
	status, result := putOutcome(created)
	writeJSON(w, status, object{"_index": r.PathValue("index"), "_id": id, "result": result})
}

func (s *server) getDoc(w http.ResponseWriter, r *http.Request) {
	ix, ok := s.index(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	source, err := ix.Get(id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, object{"_index": r.PathValue("index"), "_id": id, "found": true, "_source": source})
}

func (s *server) deleteDoc(w http.ResponseWriter, r *http.Request) {
	ix, ok := s.index(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := ix.Delete(id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, object{"_index": r.PathValue("index"), "_id": id, "result": "deleted"})
}

func (s *server) bulk(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ix, ok := s.index(w, r)
	if !ok {
		return
	}
	body, ok := readBody(w, r, maxBody)
	if !ok {
		return
	}
	items, err := parseBulk(body)
	if err != nil {
		writeError(w, err)
		return
	}
	outcomes := ix.PutMany(items)
	failed := false
	results := make([]object, 0, len(outcomes))
	for _, outcome := range outcomes {
		item := object{}
		if outcome.ID != "" {
			item["_id"] = outcome.ID
		}
		if outcome.Err != nil {
			failed = true
			status, kind := classify(outcome.Err)
			item["status"] = status
			item["error"] = object{"type": kind, "reason": outcome.Err.Error()}
		} else {
			item["status"], item["result"] = putOutcome(outcome.Created)
		}
		results = append(results, object{"index": item})
	}
	writeJSON(w, http.StatusOK, object{"took": time.Since(start).Milliseconds(), "errors": failed, "items": results})
}

func parseBulk(body []byte) ([]search.Doc, error) {
	var items []search.Doc
	var action struct {
		Index *struct {
			ID string `json:"_id"`
		} `json:"index"`
	}
	expectSource := false
	number := 0
	for line := range bytes.Lines(body) {
		number++
		line = bytes.TrimSpace(line)
		if expectSource {
			items = append(items, search.Doc{ID: action.Index.ID, Source: line})
			expectSource = false
			continue
		}
		if len(line) == 0 {
			continue
		}
		action.Index = nil
		if err := decodeStrict(line, &action); err != nil {
			return nil, fmt.Errorf("bulk line %d: %w", number, err)
		}
		if action.Index == nil {
			return nil, fmt.Errorf("bulk line %d: %w: expected {\"index\":{}} or {\"index\":{\"_id\":\"...\"}}", number, search.ErrInvalid)
		}
		expectSource = true
	}
	if expectSource {
		return nil, fmt.Errorf("%w: last bulk action has no document line", search.ErrInvalid)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: bulk body is empty", search.ErrInvalid)
	}
	return items, nil
}

func (s *server) search(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ix, ok := s.index(w, r)
	if !ok {
		return
	}
	body, ok := readBody(w, r, maxSearchBody)
	if !ok {
		return
	}
	request := struct {
		Query     json.RawMessage `json:"query"`
		Sort      json.RawMessage `json:"sort"`
		Aggs      json.RawMessage `json:"aggs"`
		Highlight json.RawMessage `json:"highlight"`
		From      int             `json:"from"`
		Size      int             `json:"size"`
	}{Size: defaultSize}
	if err := decodeStrict(body, &request); err != nil {
		writeError(w, err)
		return
	}
	command := search.SearchRequest{Query: search.Query{Bool: &search.BoolQuery{}}, From: request.From, Size: request.Size}
	var err error
	if request.Query != nil {
		command.Query, err = search.ParseQuery(request.Query)
	}
	if err == nil && request.Sort != nil {
		command.Sort, err = search.ParseSort(request.Sort)
	}
	if err == nil && request.Aggs != nil {
		command.Aggs, err = search.ParseAggregations(request.Aggs)
	}
	if err == nil && request.Highlight != nil {
		command.Highlight, err = search.ParseHighlight(request.Highlight)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := ix.Search(command)
	if err != nil {
		writeError(w, err)
		return
	}
	hits := make([]object, 0, len(result.Hits))
	for _, h := range result.Hits {
		rendered := object{"_id": h.ID, "_score": h.Score, "_source": h.Source}
		if h.Sort != nil {
			rendered["sort"] = h.Sort
		}
		if len(h.Highlights) > 0 {
			rendered["highlight"] = h.Highlights
		}
		hits = append(hits, rendered)
	}
	response := object{
		"took": time.Since(start).Milliseconds(),
		"hits": object{"total": result.Total, "max_score": result.MaxScore, "hits": hits},
	}
	if result.Aggs != nil {
		response["aggregations"] = renderAggregations(result.Aggs)
	}
	writeJSON(w, http.StatusOK, response)
}

func renderAggregations(aggs map[string]search.AggregationResult) object {
	rendered := object{}
	for name, a := range aggs {
		if a.Stats != nil {
			rendered[name] = renderStats(*a.Stats)
			continue
		}
		buckets := make([]object, 0, len(a.Buckets))
		for _, b := range a.Buckets {
			bucket := renderAggregations(b.Aggs)
			bucket["key"] = b.Key
			bucket["doc_count"] = b.Count
			buckets = append(buckets, bucket)
		}
		rendered[name] = object{"buckets": buckets, "sum_other_doc_count": a.OtherDocs}
	}
	return rendered
}

func renderStats(s search.Stats) object {
	if s.Count == 0 {
		return object{"count": 0, "min": nil, "max": nil, "avg": nil, "sum": 0}
	}
	return object{"count": s.Count, "min": s.Min, "max": s.Max, "avg": finite(s.Sum / float64(s.Count)), "sum": finite(s.Sum)}
}

func finite(value float64) any {
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return nil
	}
	return value
}

func (s *server) forceMerge(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ix, ok := s.index(w, r)
	if !ok {
		return
	}
	segments, err := ix.ForceMerge()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, object{"took": time.Since(start).Milliseconds(), "segments": segments})
}

func (s *server) index(w http.ResponseWriter, r *http.Request) (*search.Index, bool) {
	ix, err := s.engine.Index(r.PathValue("index"))
	if err != nil {
		writeError(w, err)
		return nil, false
	}
	return ix, true
}

func putOutcome(created bool) (int, string) {
	if created {
		return http.StatusCreated, "created"
	}
	return http.StatusOK, "updated"
}

func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		return body, true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		reason := fmt.Sprintf("request body is larger than %d bytes", limit)
		writeJSON(w, http.StatusRequestEntityTooLarge, errorBody(http.StatusRequestEntityTooLarge, "body_too_large", reason))
	} else {
		writeError(w, fmt.Errorf("%w: could not read request body", search.ErrInvalid))
	}
	return nil, false
}

func decodeStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: JSON body is empty", search.ErrInvalid)
		}
		return fmt.Errorf("%w: malformed JSON body: %v", search.ErrInvalid, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: unexpected data after the JSON body", search.ErrInvalid)
	}
	return nil
}

func classify(err error) (int, string) {
	switch {
	case errors.Is(err, search.ErrInvalid):
		return http.StatusBadRequest, "invalid_request"
	case errors.Is(err, search.ErrIndexNotFound):
		return http.StatusNotFound, "index_not_found"
	case errors.Is(err, search.ErrDocNotFound):
		return http.StatusNotFound, "document_not_found"
	case errors.Is(err, search.ErrIndexExists):
		return http.StatusConflict, "index_already_exists"
	case errors.Is(err, search.ErrReadOnly):
		return http.StatusServiceUnavailable, "index_read_only"
	}
	return http.StatusInternalServerError, "internal_error"
}

func writeError(w http.ResponseWriter, err error) {
	status, kind := classify(err)
	reason := err.Error()
	if status == http.StatusInternalServerError {
		log.Printf("internal error: %v", err)
		reason = "internal error"
	}
	writeJSON(w, status, errorBody(status, kind, reason))
}

func errorBody(status int, kind, reason string) object {
	return object{"status": status, "error": object{"type": kind, "reason": reason}}
}

func writeJSON(w http.ResponseWriter, status int, body object) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(body); err != nil {
		log.Printf("write response: %v", err)
	}
}
