package photostore

// DuplicateRepresentativeOrder is the exact stable order for choosing a
// representative from a matched population. Future matched-content callers
// must apply it after establishing their population, not to a global
// prefiltered winner.
const DuplicateRepresentativeOrder = `modified_at ASC, node_id ASC`

// DuplicateEarlierThan is the SQL test that node alias earlier precedes node
// alias later in DuplicateRepresentativeOrder. Keep it in step with that order.
func DuplicateEarlierThan(earlier, later string) string {
	return `(` + earlier + `.modified_at<` + later + `.modified_at OR (` + earlier + `.modified_at=` + later + `.modified_at AND ` + earlier + `.id<` + later + `.id))`
}
