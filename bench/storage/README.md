# Phos storage benchmarks

**For a searchable archive, direct SQLite was fastest in this single-writer run.** With 256 spans per batch it committed 22,826 spans/s. Sending the same data through in-process JetStream and waiting for SQLite to commit reached 13,222 spans/s. The JetStream publisher alone acknowledged 102,807 spans/s. Applications can use that earlier acknowledgment when the archive may lag behind ingestion.

## Production storage paths

Median spans/s across five runs on Windows amd64, Intel Core Ultra 7 155H, Go 1.27.5. The baseline uses the new storage interface with prepared span lookups and inserts. The optimized version also checks for existing traces and summarizes new ones from the input. All archives keep WAL, `synchronous=FULL`, indexes, revision history, trace summaries and histogram buckets.

| Spans per batch | Direct SQLite before | Direct SQLite after | JetStream → SQLite before | JetStream → SQLite after | JetStream publish only |
|---:|---:|---:|---:|---:|---:|
| 1 | 913 | 1,121 | 508 | 543 | 2,783 |
| 16 | 7,195 | 8,291 | 4,233 | 5,082 | 25,148 |
| 256 | 16,205 | 22,826 | 9,711 | 13,222 | 102,807 |

| 256 spans | Batch p50 | Batch p95 | Allocated bytes/batch |
|---|---:|---:|---:|
| Direct SQLite before | 13.48 ms | 33.77 ms | 1,617,950 |
| Direct SQLite after | 8.88 ms | 29.34 ms | 865,351 |
| JetStream → SQLite before | 23.19 ms | 55.73 ms | 4,678,707 |
| JetStream → SQLite after | 16.64 ms | 50.07 ms | 3,905,115 |
| JetStream publish only | 2.09 ms | 4.73 ms | 2,169,866 |

Trials alternated the order of baseline and optimized binaries. At 256 spans the median of within-pair speedups was 1.42× direct and 1.37× through JetStream. Both improved in four of five pairs. The host was noisy. Single-span writes bypass the shortcut, and smaller batches showed no consistent direct-write improvement. Percentiles are the medians of the five per-run percentiles.

The separate `BenchmarkArchive100000/ingest` fixture uses 1,000 traces of 100 simpler spans, split across transactions of up to 256 spans. Median time over three paired runs fell from 5.79 s to 2.42 s.

### Timing boundaries

- `BenchmarkSink` uses production `storage.Sink` implementations. One writer submits one batch at a time. The input consists of deterministic 16-span traces with attributes, events and occasional failures. Encoding is timed. Database creation, fixture generation, result checks and shutdown are outside the timer.
- `SQLite` measures through `storage.NewSink` returning after commit. `JetStreamPublish` stops after the server acknowledges the publisher. `JetStreamToSQLite` uses the real publisher and consumer and waits for the SQLite commit including its checkpoint. The consumer acknowledges delivery after commit. Its optional KV cache updates asynchronously.
- The embedded NATS server uses `DontListen`, `InProcessServer`, file storage, a single replica and `SyncAlways`. The benchmark module pins its own NATS client and server versions. These are local serialized measurements. Pipelining, remote clients and replicas can change the results.

## Log and snapshot microbenchmarks

These narrower prototypes store a batch of Phos JSON lines, optionally followed by one snapshot per complete trace. They omit the production archive's versioned projections, incremental merging and search. SQLite commits the event and snapshots together. JetStream acknowledges one publish and each KV put separately. The buffered configurations use SQLite `NORMAL` and JetStream's periodic sync, which have different loss windows.

| Write | Spans | SQLite sync | NATS sync | SQLite buffered | NATS buffered |
|---|---:|---:|---:|---:|---:|
| Append | 1 | 4,088 | 3,555 | 18,915 | 17,173 |
| Append | 16 | 23,010 | 23,199 | 68,279 | 110,410 |
| Append | 256 | 155,571 | 179,429 | 126,940 | 177,257 |
| Append and snapshot | 16 | 30,995 | 21,322 | 57,355 | 81,268 |
| Append and snapshot | 256 | 75,894 | 40,639 | 66,723 | 47,860 |

| Warm read | SQLite | NATS KV |
|---|---:|---:|
| One trace by ID | 35.7 µs | 53.4 µs |
| One minute in 60 separate values | 87.9 µs | 2,985.9 µs |
| Same minute in one value | 21.7 µs | 74.8 µs |

Reads return encoded bytes. The trace workload cycles over 512 IDs. The minute workload cycles over 16 windows and compares a SQLite range scan with 60 sequential KV gets. Reading a packed minute takes one lookup on both stores. Packing costs are excluded.

## Reproduce

Run from the repository root with Go 1.27.5. Each command measures the checked-out implementation. For a paired comparison, keep the same benchmark code and alternate builds of the storage package before and after the optimization.

```sh
go -C bench/storage test ./...
go -C bench/storage test -run '^$' -bench '^BenchmarkSink$/^spans=256$' -benchtime=128x -count=5
go -C bench/storage test -run '^$' -bench '^BenchmarkSink$/^spans=16$' -benchtime=256x -count=5
go -C bench/storage test -run '^$' -bench '^BenchmarkSink$/^spans=1$' -benchtime=512x -count=5
go test ./storage/sqlite -run '^$' -bench '^BenchmarkArchive100000$/^ingest$' -benchtime=1x -count=3
go test ./internal/dashboard -run '^$' -bench '^BenchmarkDashboardIngest$' -benchtime=128x
go -C bench/storage test -run '^$' -bench '^BenchmarkWrite$/.*/^spans=256$' -benchtime=128x -count=5
go -C bench/storage test -run '^$' -bench '^BenchmarkWrite$/.*/^spans=16$' -benchtime=1024x -count=5
go -C bench/storage test -run '^$' -bench '^BenchmarkWrite$/.*/^spans=1$' -benchtime=4096x -count=5
go -C bench/storage test -run '^$' -bench '^BenchmarkReadTrace$' -benchtime=8192x -count=5
go -C bench/storage test -run '^$' -bench '^BenchmarkReadMinute$' -benchtime=512x -count=5
```
