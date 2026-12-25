package grok

// MatchCount returns the number of named capture slots in the compiled pattern.
// It is useful for callers that want to preallocate reusable buffers.
func (g *GrokRegexp) MatchCount() int {
	return g.matchCount()
}

// MatchName returns the named capture at slot index i without allocating.
// It returns "" if g is nil or i is out of range.
func (g *GrokRegexp) MatchName(i int) string {
	if g == nil || i < 0 || i >= len(g.subMatchNames.name) {
		return ""
	}
	return g.subMatchNames.name[i]
}

// RunTo matches the content and writes results into dst when capacity allows.
// The returned slice aliases dst's backing array when reuse is possible.
func (g *GrokRegexp) RunTo(content string, trimSpace bool, dst []string) ([]string, error) {
	return g.runTo(content, trimSpace, dst)
}

func (g *GrokRegexp) RunToWithMeta(content string, trimSpace bool, dst []string, meta *RunMeta) ([]string, error) {
	return g.runToWithMeta(content, trimSpace, dst, meta)
}

// RunWithTypeInfoTo matches the content and writes typed results into dst when
// capacity allows. This is the public reusable-buffer entrypoint intended for
// pipeline-style callers that want to avoid per-call allocations.
func (g *GrokRegexp) RunWithTypeInfoTo(content string, trimSpace bool, dst []any) ([]any, error) {
	return g.runWithTypeInfoTo(content, trimSpace, dst)
}

func (g *GrokRegexp) RunWithTypeInfoToWithMeta(content string, trimSpace bool, dst []any, meta *RunMeta) ([]any, error) {
	return g.runWithTypeInfoToWithMeta(content, trimSpace, dst, meta)
}
