package main

import (
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/cliflag"
)

// rejectBlankFilters refuses a filter given a blank value. With TAG unset,
// --tag "$TAG" would otherwise drop the filter and return everything.
func rejectBlankFilters(cmd *cobra.Command, names ...string) error {
	if err := cliflag.RejectBlank(cmd, names...); err != nil {
		return usageError(fmt.Errorf("%w; give a value or leave the option out", err))
	}
	return nil
}
