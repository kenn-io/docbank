package photostore

type PhotoFacetMemoValue struct {
	Dimension                        string
	Counts                           map[string]int64
	Labels                           map[string]string
	Total, Missing, Bytes, Projected int64
}
