# gsearch

A small single-node, Elasticsearch-style search engine written in Go with only the standard library. The inverted index, BM25 ranking and query execution are implemented from scratch.

Current state: stage 1, an in-memory index behind an HTTP API. **Data is lost when the process stops.**

## Setup

Requires Go 1.26 or newer.

```bat
git clone https://github.com/guvenimat/gsearch.git
cd gsearch
go run .
```

The server listens on `127.0.0.1:9200`. Use `go run . -addr 127.0.0.1:9300` to change it. There is no authentication, so do not expose it to a network.

## API

- `PUT /{index}`: create an index with a mapping (`text`, `keyword`, `number`)
- `POST /{index}/_doc`: add a document with a generated ID
- `PUT /{index}/_doc/{id}`: add or replace a document
- `GET /{index}/_doc/{id}`, `DELETE /{index}/_doc/{id}`
- `POST /{index}/_bulk`: NDJSON, `index` actions only, one result per item
- `POST /{index}/_search`: `match`, `term`, `range`, `bool`, with `from` and `size`

## Examples for Windows cmd

Run these from the repository root in a second `cmd` window (not PowerShell, which quotes differently).

Create an index:

```bat
curl -s -X PUT http://127.0.0.1:9200/products -d "{\"mappings\":{\"properties\":{\"title\":{\"type\":\"text\"},\"brand\":{\"type\":\"keyword\"},\"price\":{\"type\":\"number\"}}}}"
```

Load the sample data. `--data-binary` matters, because `-d` strips the newlines:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_bulk --data-binary @examples/products.ndjson
```

Add, replace, read and delete a document:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_doc -d "{\"title\":\"Yellow raincoat\",\"brand\":\"Acme\",\"price\":70}"
curl -s -X PUT http://127.0.0.1:9200/products/_doc/6 -d "{\"title\":\"Black socks\",\"brand\":\"Acme\",\"price\":8}"
curl -s -X PUT http://127.0.0.1:9200/products/_doc/6 -d "{\"title\":\"Black wool socks\",\"brand\":\"Acme\",\"price\":9}"
curl -s http://127.0.0.1:9200/products/_doc/6
curl -s -X DELETE http://127.0.0.1:9200/products/_doc/6
```

`match` analyzes the text and ranks with BM25. Terms are combined with OR unless `operator` is `and`:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"match\":{\"title\":\"red shoes\"}}}"
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"match\":{\"title\":{\"query\":\"red shoes\",\"operator\":\"and\"}}}}"
```

`term` looks up the exact value:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"term\":{\"brand\":\"Globex\"}}}"
```

`range` works on number fields with `gt`, `gte`, `lt`, `lte`:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"range\":{\"price\":{\"gte\":50,\"lt\":120}}}}"
```

`bool` combines queries. `filter` and `must_not` never change the score:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"bool\":{\"must\":[{\"match\":{\"title\":\"running\"}}],\"should\":[{\"match\":{\"title\":\"red\"}}],\"filter\":[{\"range\":{\"price\":{\"lte\":100}}}],\"must_not\":[{\"term\":{\"brand\":\"Initech\"}}]}}}"
```

Paging:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"match\":{\"title\":\"red\"}},\"from\":1,\"size\":1}"
```

Errors carry an HTTP status and a JSON reason:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_doc -d "{\"colour\":\"red\"}"
```

## Behavior and limits

- Fields missing from the mapping are rejected with 400. Arrays, booleans and nested objects are not supported; `null` is stored but not indexed.
- BM25 uses `k1=1.2`, `b=0.75`. Length normalization applies to `text` only. Number `term` and `range` matches score 1.
- `should` needs at least one match when there is no `must` or `filter`; otherwise it only adds score.
- `from + size` is limited to 10,000, a search body to 1 MB and any other body to 32 MB.
- Lowercasing is language-neutral: Turkish `I` becomes `i`, not `ı`. There is no stemming or Unicode normalization.
- Numbers are 64-bit floats, so integers above 2^53 lose precision in the index (the stored source is unchanged).
- Updating a document appends a new internal slot; the old slot is not reused.

## Tests

```bat
go vet ./...
go test ./...
```

The race detector needs CGO and a C compiler. Without one, use Docker:

```bat
docker run --rm --memory 3g -v "%cd%:/src:ro" -w /src golang:1.26 go test -race ./...
```

## Roadmap

1. In-memory index and HTTP API (done)
2. WAL, immutable segment files and crash recovery
3. Delete markers and background segment merging
4. Doc values and aggregations
5. Sharding on one machine and parallel search
