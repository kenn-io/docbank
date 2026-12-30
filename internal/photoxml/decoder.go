// Package photoxml reads the XML of photo sidecars and embedded photo metadata.
package photoxml

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	// Namespace is the namespace that the prefix "xml" always has.
	Namespace = "http://www.w3.org/XML/1998/namespace"
	// DeclarationPrefix starts an attribute that declares a namespace.
	DeclarationPrefix = "xmlns"
)

type namespaceUndo struct {
	prefix, value string
	existed       bool
}

type tokenReader struct {
	decoder    *xml.Decoder
	namespaces map[string]string
	scopes     [][]namespaceUndo
}

// NewDecoder returns a decoder that refuses undeclared or invalid namespaces and
// duplicate attributes, which encoding/xml accepts.
func NewDecoder(data []byte) *xml.Decoder {
	reader := &tokenReader{
		decoder:    xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))),
		namespaces: map[string]string{"xml": Namespace},
	}
	return xml.NewTokenDecoder(reader)
}

func (r *tokenReader) Token() (xml.Token, error) {
	token, err := r.decoder.RawToken()
	if err != nil {
		return nil, err //nolint:wrapcheck // Preserve token-stream EOF for the standard decoder.
	}
	check := func(name xml.Name) error {
		if strings.Contains(name.Local, ":") {
			return errors.New("invalid XML qualified name")
		}
		if name.Space != "" && r.namespaces[name.Space] == "" {
			return fmt.Errorf("undeclared XML namespace prefix %q", name.Space)
		}
		return nil
	}
	switch t := token.(type) {
	case xml.StartElement:
		var undo []namespaceUndo
		for _, a := range t.Attr {
			prefix := a.Name.Local
			if a.Name.Space != DeclarationPrefix {
				if a.Name.Space != "" || prefix != DeclarationPrefix {
					continue
				}
				prefix = ""
			}
			if prefix == DeclarationPrefix || a.Value == "http://www.w3.org/2000/xmlns/" ||
				(prefix == "xml") != (a.Value == Namespace) || prefix != "" && a.Value == "" {
				return nil, errors.New("invalid XML namespace binding")
			}
			value, existed := r.namespaces[prefix]
			undo = append(undo, namespaceUndo{prefix, value, existed})
			r.namespaces[prefix] = a.Value
		}
		r.scopes = append(r.scopes, undo)
		if err := check(t.Name); err != nil {
			return nil, err
		}
		seen := map[xml.Name]bool{}
		for _, a := range t.Attr {
			if a.Name.Space != DeclarationPrefix {
				if err := check(a.Name); err != nil {
					return nil, err
				}
				if a.Name.Space != "" {
					a.Name.Space = r.namespaces[a.Name.Space]
				}
			}
			if seen[a.Name] {
				return nil, errors.New("duplicate XML attribute")
			}
			seen[a.Name] = true
		}
	case xml.EndElement:
		if err := check(t.Name); err != nil {
			return nil, err
		}
		if len(r.scopes) > 0 {
			undoScope := r.scopes[len(r.scopes)-1]
			for _, undo := range slices.Backward(undoScope) {
				if undo.existed {
					r.namespaces[undo.prefix] = undo.value
				} else {
					delete(r.namespaces, undo.prefix)
				}
			}
			r.scopes = r.scopes[:len(r.scopes)-1]
		}
	}
	return token, nil
}
