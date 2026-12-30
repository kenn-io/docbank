package photostore

// PhotoCaptureDatePredicate keeps checkout year selection and photo queries on
// the same timeline/source-metadata date rule. The parameter may occur twice.
func PhotoCaptureDatePredicate(alias, operator, parameter string) string {
	timeline := `SELECT 1 FROM photo_files tf JOIN photo_timeline pl ON pl.file_id=tf.file_id WHERE tf.node_id=` + alias + `.node_id`
	return `(EXISTS (` + timeline + ` AND pl.day` + operator + ` ` + parameter + `) OR EXISTS (` +
		`SELECT 1 FROM source_metadata_heads h JOIN photo_technical_metadata p ON p.generation_id=h.generation_id WHERE h.source_sha256=` + alias + `.blob_hash AND p.capture_date<>'' AND p.capture_date` + operator + ` ` + parameter + `))`
}
