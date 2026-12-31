# GSearch

A small single-node, Elasticsearch-style search engine written in Go with only the standard library. The inverted index, BM25 ranking and query execution are implemented from scratch.

Current state: stage 4. Search supports full-text ranking, filters, sorting and aggregations. Writes go to a write-ahead log, indexes are flushed to immutable segment files that are merged in the background, and a crashed server recovers on restart.

## Setup

Requires Go 1.26 or newer.

```bat
git clone https://github.com/guvenimat/GSearch.git
cd GSearch
go run .
```

The server listens on `127.0.0.1:9200`. Data is kept in `data` under the current directory. Use `-addr` and `-data` to change them, for example `go run . -addr 127.0.0.1:9300 -data C:\gsearch-data`. Keep the data directory out of synced folders such as OneDrive, which can lock files while the server is replacing them. There is no authentication, so do not expose it to a network.

## API

- `PUT /{index}`: create an index with a mapping (`text`, `keyword`, `number`)
- `POST /{index}/_doc`: add a document with a generated ID
- `PUT /{index}/_doc/{id}`: add or replace a document
- `GET /{index}/_doc/{id}`, `DELETE /{index}/_doc/{id}`
- `POST /{index}/_bulk`: NDJSON, `index` actions only, one result per item
- `POST /{index}/_search`: `match`, `term`, `range`, `bool`, with `from`, `size`, `sort` and `aggs`
- `POST /{index}/_forcemerge`: merge everything into one segment and wait for it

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

Sort by keyword or number fields. Documents without the field come last:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"match\":{\"title\":\"red\"}},\"sort\":[{\"price\":\"desc\"},\"brand\"]}"
```

Aggregations cover every matching document, not just the returned page. `terms` groups a keyword field, `stats` summarizes a number field, `histogram` groups numbers into fixed intervals, and `aggs` inside a `terms` or `histogram` runs per bucket. Leave out `query` to use all documents:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"size\":0,\"aggs\":{\"brands\":{\"terms\":{\"field\":\"brand\",\"size\":5},\"aggs\":{\"price\":{\"stats\":{\"field\":\"price\"}}}}}}"
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"size\":0,\"query\":{\"match\":{\"title\":\"red\"}},\"aggs\":{\"prices\":{\"histogram\":{\"field\":\"price\",\"interval\":50}}}}"
```

Merge all segments and drop deleted documents from disk:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_forcemerge
```

Errors carry an HTTP status and a JSON reason:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_doc -d "{\"colour\":\"red\"}"
```

## Storage

Each index has its own directory:

- `NNNNNN.wal`: the write-ahead log. Every record has a length and a CRC32. A write is synced to disk before it is applied and acknowledged; a bulk request is synced once.
- `NNNNNN.seg`: an immutable segment with documents, delta-encoded posting lists, field lengths and numbers, followed by a CRC32.
- `manifest.json`: the mapping, the live segments with their deleted documents, and the current WAL. It is replaced atomically by renaming.

When the WAL reaches 16 MB, or on a clean shutdown, the in-memory part becomes a new segment and a new WAL starts. Searches keep running during the disk writes. On startup the segments are loaded into memory and the WAL is replayed; an incomplete record at its end is cut off. A segment with a wrong checksum stops the server from starting instead of returning wrong results.

Segments are merged in the background, one merge at a time per index. Four segments of similar size become one, and a segment with more than 30% deleted documents is rewritten on its own. Searches and writes continue while the new file is built; documents deleted in the meantime are marked in the new segment before it goes live. A crash during a merge leaves the old segments in use.

If a WAL write fails, the index becomes read-only and writes return 503 until the server is restarted.

## Behavior and limits

- Fields missing from the mapping are rejected with 400. Arrays, booleans and nested objects are not supported; `null` is stored but not indexed.
- BM25 uses `k1=1.2`, `b=0.75`. Length normalization applies to `text` only. Number `term` and `range` matches score 1.
- `should` needs at least one match when there is no `must` or `filter`; otherwise it only adds score.
- `terms` counts are exact and sorted by count, then key; documents outside the returned buckets are in `sum_other_doc_count`. `histogram` leaves out empty buckets. One response holds at most 10,000 buckets, nested up to 5 levels.
- Aggregations and sorting use columns (doc values): numbers in a flat array with a presence bitmap, keywords as ordinals into a term list. The columns are built in memory when a segment is loaded or merged and are not stored separately on disk.
- `from + size` is limited to 10,000, a search body to 1 MB and any other body to 32 MB.
- Lowercasing is language-neutral: Turkish `I` becomes `i`, not `ı`. There is no stemming or Unicode normalization.
- Numbers are 64-bit floats, so integers above 2^53 lose precision in the index (the stored source is unchanged).
- Documents deleted or replaced after their segment was flushed never show up in results, but they still count in BM25 statistics and take disk space until their segment is merged. Scores can therefore change slightly after a merge.
- The whole index is held in memory. A merge temporarily needs extra memory for the segments it combines.
- A bulk request is not atomic: after a crash, part of an unacknowledged request may be present.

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
2. WAL, immutable segment files and crash recovery (done)
3. Background segment merging (done)
4. Doc values and aggregations (done)
5. Sharding on one machine and parallel search
