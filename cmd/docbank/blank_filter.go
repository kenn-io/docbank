package main

import (
	"fmt"

	"github.com/spf13/pflag"
)

// keepBlankSlice is a StringSlice option that keeps an empty repeat, which pflag
// drops, so cliflag.RejectBlank sees `--asset <id> --asset ""`.
type keepBlankSlice struct {
	pflag.Value
	pflag.SliceValue
}

func (s keepBlankSlice) Set(value string) error {
	if value == "" {
		value = `""` // one empty CSV field
	}
	if err := s.Value.Set(value); err != nil {
		return fmt.Errorf("parsing list value: %w", err)
	}
	return nil
}

func keepBlankRepeats(flags *pflag.FlagSet, names ...string) {
	for _, name := range names {
		flag := flags.Lookup(name)
		if slice, ok := flag.Value.(pflag.SliceValue); ok {
			flag.Value = keepBlankSlice{Value: flag.Value, SliceValue: slice}
			// pflag only knows its own list types' empty default, so --help
			// would show "(default [])" for this one.
			if flag.DefValue == "[]" {
				flag.DefValue = ""
			}
		}
	}
}
