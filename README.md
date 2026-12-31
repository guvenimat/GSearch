# GSearch

A small single-node, Elasticsearch-style search engine written in Go with only the standard library. The inverted index, BM25 ranking and query execution are implemented from scratch.

Search supports full-text ranking, exact phrases, prefixes, typo tolerance, highlighting, filters, sorting and aggregations. Writes go to a write-ahead log, indexes are flushed to immutable segment files that are merged in the background, and a crashed server recovers on restart. An index can be split into shards that are written and searched in parallel.

![Search page with highlighted results, filters and scores](docs/search-page.png)

## Setup

Requires Go 1.26 or newer.

```bat
git clone https://github.com/guvenimat/GSearch.git
cd GSearch
go run .
```

The server listens on `127.0.0.1:9200`. Data is kept in `data` under the current directory. Use `-addr` and `-data` to change them, for example `go run . -addr 127.0.0.1:9300 -data C:\gsearch-data`. Keep the data directory out of synced folders such as OneDrive, which can lock files while the server is replacing them. There is no authentication, so do not expose it to a network.

Open http://127.0.0.1:9200/ in a browser for the search page.

## Search page

The server includes a small search page at `/`, embedded in the binary. It works with any index: it reads the mapping and offers search as you type with typo tolerance and highlighting, filters with counts for keyword fields, ranges for number fields, sorting and paging. It also shows the request body it sends, which is a quick way to learn the query format. On an empty server it can load a sample catalog into an index named `demo`.

## API

- `GET /_indexes`: list the indexes with their mapping, shard count and number of documents
- `PUT /{index}`: create an index with a mapping (`text`, `keyword`, `number`), an optional `analyzer` per text field (`standard` or `turkish`) and optionally `settings.shards` (1 to 64, default 1, fixed after creation)
- `POST /{index}/_doc`: add a document with a generated ID
- `PUT /{index}/_doc/{id}`: add or replace a document
- `GET /{index}/_doc/{id}`, `DELETE /{index}/_doc/{id}`
- `POST /{index}/_bulk`: NDJSON, `index` actions only, one result per item
- `POST /{index}/_search`: `match`, `match_phrase`, `match_bool_prefix`, `term`, `prefix`, `range`, `bool`, with `from`, `size`, `sort`, `aggs` and `highlight`
- `POST /{index}/_forcemerge`: merge everything into one segment and wait for it

## Examples for Windows cmd

Run these from the repository root in a second `cmd` window (not PowerShell, which quotes differently).

Create an index:

```bat
curl -s -X PUT http://127.0.0.1:9200/products -d "{\"mappings\":{\"properties\":{\"title\":{\"type\":\"text\"},\"brand\":{\"type\":\"keyword\"},\"price\":{\"type\":\"number\"}}}}"
```

Create an index with four shards:

```bat
curl -s -X PUT http://127.0.0.1:9200/events -d "{\"settings\":{\"shards\":4},\"mappings\":{\"properties\":{\"message\":{\"type\":\"text\"}}}}"
```

Create an index with a Turkish text field. A search for `kitap` then also finds `kitaplar`:

```bat
curl -s -X PUT http://127.0.0.1:9200/books -d "{\"mappings\":{\"properties\":{\"title\":{\"type\":\"text\",\"analyzer\":\"turkish\"}}}}"
curl -s -X PUT http://127.0.0.1:9200/books/_doc/1 -d "{\"title\":\"Eski kitaplar\"}"
curl -s -X POST http://127.0.0.1:9200/books/_search -d "{\"query\":{\"match\":{\"title\":\"kitap\"}}}"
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

`match_phrase` finds the words next to each other and in the same order:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"match_phrase\":{\"title\":\"running shoes\"}}}"
```

`fuzziness` lets `match` accept misspelled words. It is the number of allowed edits, `0` to `2`, or `auto`. An edit is one inserted, deleted, replaced or swapped letter:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"match\":{\"title\":{\"query\":\"runing sheos\",\"fuzziness\":\"auto\"}}}}"
```

`match_bool_prefix` is made for search as you type. It works like `match`, but the last word only has to be the start of a word. `prefix` does the same for a single value without analyzing it:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"match_bool_prefix\":{\"title\":\"red sho\"}}}"
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"prefix\":{\"brand\":\"Ini\"}}}"
```

`highlight` returns the listed text fields with the matching words marked. The default tags are `<em>` and `</em>`:

```bat
curl -s -X POST http://127.0.0.1:9200/products/_search -d "{\"query\":{\"match\":{\"title\":\"red shoes\"}},\"highlight\":{\"fields\":{\"title\":{}},\"pre_tag\":\"[\",\"post_tag\":\"]\"}}"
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

Each index has its own directory with `index.json`, which holds the number of shards, and one directory per shard:

- `NNNNNN.wal`: the write-ahead log. Every record has a length and a CRC32. A write is synced to disk before it is applied and acknowledged; a bulk request is synced once.
- `NNNNNN.seg`: an immutable segment with documents, delta-encoded posting lists with word positions, field lengths and numbers, followed by a CRC32.
- `manifest.json`: the mapping, the live segments with their deleted documents, and the current WAL. It is replaced atomically by renaming.

When the WAL reaches 16 MB, or on a clean shutdown, the in-memory part becomes a new segment and a new WAL starts. Searches keep running during the disk writes. On startup the segments are loaded into memory and the WAL is replayed; an incomplete record at its end is cut off. A segment with a wrong checksum stops the server from starting instead of returning wrong results.

Segments are merged in the background, one merge at a time per shard. Four segments of similar size become one, and a segment with more than 30% deleted documents is rewritten on its own. Searches and writes continue while the new file is built; documents deleted in the meantime are marked in the new segment before it goes live. A crash during a merge leaves the old segments in use.

Segments written before word positions were added are reindexed from their stored documents on the first start and replaced one by one. Older versions of the server cannot open a data directory that a newer version has written to.

If a WAL write fails, the shard becomes read-only and writes to it return 503 until the server is restarted. Other shards keep working.

## Sharding

A document goes to the shard given by the FNV-1a hash of its ID. Each shard has its own WAL, segments, locks and merges. A search runs on all shards in parallel, and the partial hits and aggregations are combined. BM25 statistics are collected across all shards first, so scores and counts do not depend on the number of shards; only the order of equal scores can differ.

Measured on a 16-thread desktop with 800,000 documents of 18 words, one segment per shard. Each cell shows the median latency of a single client and the throughput of 16 concurrent clients on the same machine, as the median of three runs. Throughput varied noticeably between runs:

| | 1 shard | 2 shards | 4 shards | 8 shards |
|---|---|---|---|---|
| Bulk load | 7.6 s | 4.7 s | 4.3 s | 3.0 s |
| `match`, common terms | 6.0 ms, 797/s | 4.2 ms, 947/s | 2.7 ms, 929/s | 1.6 ms, 992/s |
| `match_phrase`, common terms | 6.3 ms, 1317/s | 5.0 ms, 714/s | 2.7 ms, 1357/s | 1.5 ms, 1151/s |
| `terms` + `stats`, all documents | 12.4 ms, 241/s | 8.6 ms, 248/s | 6.1 ms, 228/s | 5.0 ms, 227/s |
| `histogram`, all documents | 23.2 ms, 247/s | 14.2 ms, 175/s | 8.9 ms, 240/s | 6.1 ms, 225/s |

Shards make loading and single heavy queries faster. When many clients already keep the CPU busy they add little or no throughput, and small indexes do not need them.

## Behavior and limits

- Fields missing from the mapping are rejected with 400. Arrays, booleans and nested objects are not supported; `null` is stored but not indexed.
- BM25 uses `k1=1.2`, `b=0.75`. Length normalization applies to `text` only. Number `term` and `range` matches score 1.
- A phrase is scored like a single word: its frequency is the number of times it occurs, and its IDF is the sum of the IDFs of its words. There is no `slop`.
- `fuzziness: "auto"` allows no edits for words of 1 or 2 letters, one for 3 to 5 and two for longer ones. In a Turkish field the length of the typed word counts, but a stem of 1 or 2 letters allows no edits and one of 3 or 4 letters only one. Each word uses the 50 closest terms of the index. A similar term scores lower the more edits it needs, and all of them share one IDF so that rare misspellings do not win. Words over 64 letters must match exactly, and a fuzzy `match` can have at most 64 words.
- A prefix match always scores 1. Prefix and fuzzy lookups use a sorted term list in flushed segments. The part of the index that is not flushed yet has to be scanned: with 370,000 distinct words a fuzzy search took 1 to 10 ms on merged segments and up to 80 ms with a large unflushed part.
- `highlight` returns the whole field, not fragments, and does not escape HTML in the text. Escape it before showing it on a page. Words from `must_not` are never marked.
- `should` needs at least one match when there is no `must` or `filter`; otherwise it only adds score.
- `terms` counts are exact and sorted by count, then key; documents outside the returned buckets are in `sum_other_doc_count`. `histogram` leaves out empty buckets. One response holds at most 10,000 buckets, nested up to 5 levels.
- Aggregations and sorting use columns (doc values): numbers in a flat array with a presence bitmap, keywords as ordinals into a term list. The columns are built in memory when a segment is loaded or merged and are not stored separately on disk.
- `from + size` is limited to 10,000, a search body to 1 MB and any other body to 32 MB.
- The `standard` analyzer lowercases without regard to language, so `I` becomes `i`, and does not stem. There is no Unicode normalization.
- The `turkish` analyzer lowercases `I` to `ı` and `İ` to `i`, drops suffixes after an apostrophe (`Ankara'da`) and removes common noun suffixes. It is a small rule-based stemmer without a dictionary: verbs are not handled, words with one vowel only lose the plural (`evler` matches `ev`, `evde` does not), and genitives like `arabanın` are not reduced to `araba`. English words with a capital `I` are lowercased the Turkish way too.
- The analyzer of a field cannot be changed after the index is created. `prefix` and `term` queries are not analyzed.
- Numbers are 64-bit floats, so integers above 2^53 lose precision in the index (the stored source is unchanged).
- Documents deleted or replaced after their segment was flushed never show up in results, but they still count in BM25 statistics and take disk space until their segment is merged. Scores can therefore change slightly after a merge.
- The whole index is held in memory. A merge temporarily needs extra memory for the segments it combines.
- Each shard flushes at 16 MB of WAL and syncs its own files, so many shards mean more files and more work at startup.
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
5. Sharding on one machine and parallel search (done)
6. Phrase queries and highlighting (done)
7. Search page (done)
8. Prefix and fuzzy search (done)
9. Turkish analyzer (done)
