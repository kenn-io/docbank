package photostore

// CurrentPhotoSourcePredicate limits face evidence to a live image or RAW member.
// kind='file' is implied: the nodes CHECK requires a file for a non-null current_version_id.
func CurrentPhotoSourcePredicate(file, node, version string) string {
	return file + `.role IN ('image','raw') AND ` + node + `.trashed_at IS NULL AND ` + node + `.current_version_id=` + version
}

func PersonVersionVisibleSQL(version string) string {
	return `NOT EXISTS(SELECT 1 FROM content_versions visible_version JOIN photo_files visible_file ON visible_file.node_id=visible_version.node_id JOIN photo_assets visible_asset ON visible_asset.asset_id=visible_file.asset_id WHERE visible_version.version_id=` + version + ` AND visible_asset.hidden_at IS NOT NULL)`
}
