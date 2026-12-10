# Source maps

What this is: how a minified browser frame becomes a readable one. Upload once per release, and
`/issues/{id}` renders the original file, line, column, function and the surrounding source. Read it
when you wire a producer's build step or change the issue detail page (R2-4, iniznet/nightpost#48).

## Shape

```mermaid
sequenceDiagram
  participant Build as Build step
  participant API as POST /ingest/{project}/sourcemaps
  participant DB as sourcemaps (gzip BLOB)
  participant Reader as /issues/{id}
  Build->>API: {release, filename, map} + X-Monitor-Key
  API->>API: normalize filename, validate v3, cap 5 MB / 25 MB per release
  API->>DB: upsert (project, release, filename)
  Note over Build,DB: ingest is unchanged — no map is read on the hot path
  Reader->>DB: SELECT by (issue.ProjectKey, release, normalized filename)
  DB-->>Reader: gzip map
  Reader->>Reader: decode VLQ, resolve (line, col), attach ±2 source lines
  Reader-->>Reader: raw frame when the map is missing or corrupt
```

## Invariants

- **Symbolication happens at render time.** Ingest stores the frame exactly as sent; the map is read
  only when somebody opens the issue. A broken or missing map degrades to the raw frame.
- **The scope is `(project_key, release, filename)`.** The project comes from the ISSUE, never from
  the request, so a map uploaded by one tenant can never resolve another tenant's frame.
- **`filename` is normalised on both sides** by `sourcemap.NormalizeFilename`: scheme, host, query,
  fragment, leading slash and traversal are stripped, so an upload naming
  `https://cdn.example/assets/app.js?v=2` is found by a frame naming `/assets/app.js`.
- **The upload is capped twice**: 5 MB uncompressed per file, 25 MB per `(project, release)`. Both
  answer `413` before anything is written. A re-upload replaces its own contribution instead of
  growing the bucket.
- **The map must be a v3 map with mappings.** Anything else is `400`, refused at upload so the
  reader never has to guess whether a failure is its own.
- **A share link gets the mapped location, never the source.** The bundled `sourcesContent` is the
  client's property; `/share/{token}/issues/{id}` renders `file:line:col` and the function name.

## Storage

`sourcemaps` holds one row per `(project_key, release, filename)`: the gzipped map, its uncompressed
size, and a timestamp. Miles of history are not kept: `PruneSourcemapsBefore` runs in the retention
ticker in 500-row chunks, and clearing a project deletes its maps with the rest of its data.

## Failure modes

| Symptom | Cause | Answer |
|---|---|---|
| `401` on upload | No `X-Monitor-Key` (or a rotated key) for a keyed project | Send the project's ingest key |
| `400` on upload | Not JSON, `version` is not 3, no `mappings`, or a traversal filename | Fix the producer; nothing was stored |
| `413` on upload | Over 5 MB uncompressed, or the release bucket over 25 MB | Upload the files that matter, or split the release |
| A frame still shows the minified file | No map for that `(project, release, filename)` | Check the release string the producer sends |
| A frame shows the file but no source lines | The map has no `sourcesContent` | Rebuild with `sourcesContent` enabled |
| The wrong frame is highlighted | The segment is the nearest one at or before the column | Nothing; that is the specification |
| Every frame is raw after an upgrade | The map aged out with the retention window | Re-upload, or raise the retention days |

## Operations

```sh
# the executable half of the contract
go test ./internal/ingest -run TestWireVectors
# the decoder
go test ./internal/sourcemap
# upload one map by hand (the payload is {release, filename, map})
curl -sS -X POST https://monitor.example/ingest/my-app/sourcemaps \
  -H "X-Monitor-Key: $NIGHTPOST_KEY" -H 'Content-Type: application/json' \
  --data-binary @upload.json
```

`WIRE_SPEC.md` carries the endpoint's normative description and
`testdata/wire/11-sourcemap-upload.json` is its frozen vector.
