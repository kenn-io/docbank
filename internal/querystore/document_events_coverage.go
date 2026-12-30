package querystore

func DocumentEventFreshIndexedSQL(attempt, dirty, head, generation, epoch, contract, fingerprint string) string {
	return attempt + `.input_epoch=` + epoch + ` AND ` + attempt + `.input_revision=COALESCE(` + dirty + `.revision,0)
		AND ` + attempt + `.state='indexed' AND ` + head + `.input_epoch=` + attempt + `.input_epoch
		AND ` + generation + `.inputs_sha256=` + attempt + `.inputs_sha256 AND ` + generation + `.contract_version=` + contract + `
		AND ` + generation + `.deriver_fingerprint=` + fingerprint
}
