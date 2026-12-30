package photostore

type CompiledRoleMatch struct {
	Person  string
	Roles   []string
	Mention CompiledQueryFragment
}
