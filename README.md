# grok

This library is a fork of [github.com/vjeantet/grok](https://github.com/vjeantet/grok) that parses grok patterns in Go.

Compiled patterns execute via a pure-Go 1.18 **3-tier Lazy DFA engine** built directly on Go's `regexp/syntax` (`syntax.Perl`):
1. **SIMD Literal Prefilter**: Sound `literalPrefix` / `requiredLiteral` extraction backed by stdlib `strings.Index`.
2. **Forward/Reverse Lazy DFA + Windowed Pooled Backtracker**: UTF-8 byte-level Thompson NFA, byte equivalence class compression, 3-regime origin tracking (skipping Reverse DFA on origin matches), bounded `512 KiB` per-goroutine cache with self-healing thrash backoff, and windowed bounded capture extraction.
3. **Stdlib Fallback & Kill-Switch**: Automatic fallback to Go stdlib `regexp.Regexp` on invalid UTF-8 (`U+FFFD`), DFA thrash, or backtracker caps, with a process-wide kill-switch via `grok.SetDFAEngineEnabled(false)` or `GUANCE_GROK_DISABLE_DFA=1`.

All execution maintains 100% syntax and semantic compatibility with Go's standard library `regexp` with zero `unsafe`, zero assembly, and zero external dependencies.

## Usage

### Denormalize and Compile

```go
denormalized, errs := DenormalizePatternsFromMap(CopyDefalutPatterns())
if len(errs) == 0 {
  g, err := CompilePattern("%{DAY:day}", grok.PatternStorage{denormalized})
  if err == nil {
    ret, _ := g.Run("Tue qds", false)
  }
}
```

## Example

```go
package main

import (
  "fmt"

  "github.com/GuanceCloud/grok"
)

func main() {
  de, errs := grok.DenormalizePatternsFromMap(grok.CopyDefalutPatterns())
  if len(errs) != 0 {
    fmt.Print(errs)
    return
  }
  g, err := grok.CompilePattern("%{COMMONAPACHELOG}", grok.PatternStorage{de})
  if err != nil {
    fmt.Print(err)
  }
  ret, err := g.Run(`127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`, true)
  if err != nil {
    fmt.Print(err)
  }
  for k, name := range g.MatchNames() {
    fmt.Printf("%+15s: %s\n", name, ret[k])
  }
}
```

### Reusable & Zero-Boxing Entry Points

For callers such as `pipeline-go` that want to avoid allocations or boxing:

```go
// Zero-allocation / zero-boxing streaming callback:
err := g.RunEach(line, true, func(idx int, name, raw string, kind grok.ValueKind) bool {
  switch kind {
  case grok.ValueKindInt:
    _ = grok.ParseInt(raw)
  case grok.ValueKindFloat:
    _ = grok.ParseFloat(raw)
  case grok.ValueKindBool:
    _ = grok.ParseBool(raw)
  }
  return true
})

// Reusable slice buffers:
buf := make([]any, 0, g.MatchCount())
ret, err := g.RunWithTypeInfoTo(line, true, buf)
```

For observability and compile-time complexity checks, use `RunEachWithMeta` / `RunToWithMeta` (inspecting `RunMeta.Path` and `RunMeta.FallbackReason`) and `g.Stats()` / `grok.AnalyzePattern(...)`.

For multi-pattern pipelines, compile a `MatcherSet` and reuse one buffer sized
from the largest matcher:

```go
buf := make([]string, 0, set.MatchCount())
id, ret, err := set.RunFirstTo(line, true, buf)
```

output:

```txt
     clientip: 127.0.0.1
        ident: -
         auth: -
    timestamp: 23/Apr/2014:22:58:32 +0200
         verb: GET
      request: /index.php
  httpversion: 1.1
   rawrequest:
     response: 404
        bytes: 207
```
