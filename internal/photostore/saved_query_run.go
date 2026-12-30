package photostore

func NullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
