package domain

// Hit is one segment recalled by a search, with the score that recalled it and the
// name of the source it belongs to.
//
// It lives in the leaf package because it is the value that crosses the boundary
// between storage and retrieval: the store knows how to find rows and what the
// source was called, and retrieval must not go and read either of those again to
// render a result.
//
// Score carries no unit: it is whatever the recall scan measured, kept for logging
// and debugging. Ordering is that scan's and nothing rewrites it afterwards, so two
// Scores side by side are not a comparison any rule defines.
type Hit struct {
	Segment    Segment `json:"segment"`
	Score      float64 `json:"score"`
	SourceName string  `json:"source_name"`
}

// SegmentRef names a chunk by position rather than by identity: a document and the
// place in it.
//
// It exists because the code that wants a chunk's neighbour does not know that
// chunk's id. Asking for "the row at ordinal 6 of this document" is the question;
// deriving the id string instead would make retrieval depend on how ingest happens
// to spell ids, which is a fact it has no business knowing.
//
// Ordinal is a document's own counting, dense from 0, and it restarts per derived
// document — a PDF's page text and its page rasters are two documents, so a position
// is only meaningful together with the document it is a position in.
type SegmentRef struct {
	DocID   string `json:"doc_id"`
	Ordinal int    `json:"ordinal"`
}
