package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// unsignedExecutableMemory is the one entitlement macOS release executables
// need: the embedded PDF engine compiles WebAssembly into memory it maps
// without MAP_JIT, which the hardened runtime otherwise refuses to execute.
const unsignedExecutableMemory = "com.apple.security.cs.allow-unsigned-executable-memory"

type plistElement struct {
	XMLName xml.Name `xml:""`
	Text    string   `xml:",chardata"`
	Inner   string   `xml:",innerxml"`
}

// parseBooleanPlist reads an XML property list whose top-level dictionary
// holds only boolean values. It rejects binary property lists and any other
// value type, so a contract check cannot mistake <integer>1</integer> for true.
func parseBooleanPlist(data []byte) (map[string]bool, error) {
	if !bytes.HasPrefix(data, []byte("<?xml")) {
		return nil, errors.New("not an XML property list")
	}
	var plist struct {
		XMLName xml.Name `xml:"plist"`
		Dicts   []struct {
			Entries []plistElement `xml:",any"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal(data, &plist); err != nil {
		return nil, fmt.Errorf("parse property list: %w", err)
	}
	if len(plist.Dicts) != 1 {
		return nil, fmt.Errorf("found %d top-level dictionaries, want 1", len(plist.Dicts))
	}
	entries := plist.Dicts[0].Entries
	if len(entries)%2 != 0 {
		return nil, errors.New("dictionary has a key without a value")
	}
	values := make(map[string]bool, len(entries)/2)
	for i := 0; i < len(entries); i += 2 {
		key, value := entries[i], entries[i+1]
		if key.XMLName.Local != "key" || strings.Contains(key.Inner, "<") {
			return nil, fmt.Errorf("dictionary entry %d starts with <%s>, want a plain <key>", i/2, key.XMLName.Local)
		}
		if _, ok := values[key.Text]; ok {
			return nil, fmt.Errorf("duplicate key %q", key.Text)
		}
		if strings.TrimSpace(value.Inner) != "" {
			return nil, fmt.Errorf("%q has content, want an empty <true/> or <false/>", key.Text)
		}
		switch value.XMLName.Local {
		case "true":
			values[key.Text] = true
		case "false":
			values[key.Text] = false
		default:
			return nil, fmt.Errorf("%q is <%s>, want a boolean", key.Text, value.XMLName.Local)
		}
	}
	return values, nil
}

// The release process signs macOS executables with this file. Widening it
// grants every native library in the process a weaker memory policy.
func TestEntitlementsGrantOnlyUnsignedExecutableMemory(t *testing.T) {
	data, err := os.ReadFile("docbank.entitlements")
	require.NoError(t, err)
	got, err := parseBooleanPlist(data)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{unsignedExecutableMemory: true}, got)
}

func TestEntitlementsRejectNonBooleanValues(t *testing.T) {
	const header = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0">`
	for name, data := range map[string]string{
		"binary":    "bplist00\xd1\x01\x02",
		"integer":   header + `<dict><key>` + unsignedExecutableMemory + `</key><integer>1</integer></dict></plist>`,
		"string":    header + `<dict><key>` + unsignedExecutableMemory + `</key><string>true</string></dict></plist>`,
		"duplicate": header + `<dict><key>a</key><true/><key>a</key><false/></dict></plist>`,
		"missing":   header + `<dict><key>` + unsignedExecutableMemory + `</key></dict></plist>`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseBooleanPlist([]byte(data))
			require.Error(t, err)
		})
	}
}
