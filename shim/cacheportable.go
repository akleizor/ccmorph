package shim

// portableCacheMarkers rewrites the cache_control markers of body into the
// form any upstream can honor, for the non-first-party targets the pipeline
// already rewrites for. ttl and scope are honored only by Anthropic's own
// endpoint; a gateway with no 5m-versus-1h write tier keeps one cache entry
// per session prefix, and a 5m fork interleaved with the session's 1h main
// turn presents that prefix in two shapes which evict each other. Whether a
// body carries a marker is decided by the decoded member walk below and never
// by a scan of the raw bytes: a member name written with an escape spelling
// decodes to cache_control just the same, and only the walk can see it. The
// portable marker keeps every other member, in order, with its original
// bytes. A body with no markers, or markers with nothing to drop, keeps its
// exact bytes and its parse count, as the server-tool rewrite does: the walk
// reads only the parse the caller already holds.
func (s *Server) portableCacheMarkers(body []byte, d *doc) ([]byte, *doc) {
	if d == nil {
		return body, d
	}
	ed := cacheMarkerEdits(d)
	if len(ed) == 0 {
		return body, d
	}
	out, ok := encodeBody(body, ed, false)
	if !ok {
		return body, d
	}
	return out, reparse(out, d)
}

// cacheMarkerEdits lists a replacement for every marker that carries a field
// only Anthropic's endpoint acts on. Markers are read where the Messages API
// can carry one: the top-level automatic breakpoint, a tool declaration, a
// system block, and a message content block — including a block nested in a
// tool_result's content, two levels down, the deepest place the API defines
// one. The members are walked in document order, so the edits come out
// ascending. A marker's value span holds its own fields only, so no edit can
// contain another. A tool's input object is never entered: keys inside it are
// the model's, not the request's.
func cacheMarkerEdits(d *doc) []Edit {
	var ed []Edit
	marker := func(sp Span) { appendPortableMarker(&ed, d.b, sp) }
	var blocks func(Span, int)
	blocks = func(sp Span, depth int) {
		if sp.End <= sp.Start || d.b[sp.Start] != '[' {
			return
		}
		elems, _ := Array(d.b, sp.Start)
		for _, el := range elems {
			if el.End <= el.Start || d.b[el.Start] != '{' {
				continue
			}
			ms, _ := Object(d.b, el.Start)
			for _, m := range ms {
				switch m.Key {
				case "cache_control":
					marker(m.Value)
				case "content":
					if depth < 2 {
						blocks(m.Value, depth+1)
					}
				}
			}
		}
	}
	for _, m := range d.ms {
		switch m.Key {
		case "cache_control":
			marker(m.Value)
		case "system", "tools", "messages":
			blocks(m.Value, 0)
		}
	}
	return ed
}

// appendPortableMarker appends the portable form of the marker value at sp:
// the same object without ttl and scope, kept members verbatim and in order.
// It appends nothing for a value that is not an object (a marker which is not
// an object marks nothing) or a marker that already carries no such field.
func appendPortableMarker(ed *[]Edit, b []byte, sp Span) {
	if sp.End <= sp.Start || b[sp.Start] != '{' {
		return
	}
	ms, _ := Object(b, sp.Start)
	drop := false
	for _, m := range ms {
		if m.Key == "ttl" || m.Key == "scope" {
			drop = true
			break
		}
	}
	if !drop {
		return
	}
	raw := make([]byte, 0, sp.End-sp.Start)
	raw = append(raw, '{')
	for _, m := range ms {
		if m.Key == "ttl" || m.Key == "scope" {
			continue
		}
		if len(raw) > 1 {
			raw = append(raw, ',')
		}
		raw = append(raw, Quote(m.Key)...)
		raw = append(raw, ':')
		raw = append(raw, b[m.Value.Start:m.Value.End]...)
	}
	raw = append(raw, '}')
	*ed = append(*ed, Edit{Start: sp.Start, End: sp.End, Raw: raw})
}
