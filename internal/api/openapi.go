package api

import (
	"encoding"
	"encoding/json/v2"
	"fmt"
	"go/token"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/docbank/internal/config"
)

var (
	timeType              = reflect.TypeFor[time.Time]()
	schemaProviderType    = reflect.TypeFor[huma.SchemaProvider]()
	schemaTransformerType = reflect.TypeFor[huma.SchemaTransformer]()
	textUnmarshalerType   = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// apiSchemaRegistry is a per-API huma.Registry whose slice and array schemas
// default to non-nullable without mutating Huma's process-wide
// DefaultArrayNullable setting. JSON v2 marshals nil slices as empty arrays,
// so Docbank's schemas keep arrays non-nullable while an embedding host's Huma
// APIs keep Huma's defaults.
type apiSchemaRegistry struct {
	prefix  string
	schemas map[string]*huma.Schema
	types   map[string]reflect.Type
	seen    map[reflect.Type]bool
	namer   func(reflect.Type, string) string
	aliases map[reflect.Type]reflect.Type
}

var _ huma.Registry = (*apiSchemaRegistry)(nil)

func newAPISchemaRegistry() huma.Registry {
	return &apiSchemaRegistry{
		prefix:  "#/components/schemas/",
		schemas: map[string]*huma.Schema{},
		types:   map[string]reflect.Type{},
		seen:    map[reflect.Type]bool{},
		aliases: map[reflect.Type]reflect.Type{},
		namer:   apiSchemaName,
	}
}

func (r *apiSchemaRegistry) Schema(t reflect.Type, allowRef bool, hint string) *huma.Schema {
	origType := t
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if alias, ok := r.aliases[t]; ok {
		return r.Schema(alias, allowRef, hint)
	}

	ptrT := reflect.PointerTo(t)
	isSchemaProvider := t.Implements(schemaProviderType) || ptrT.Implements(schemaProviderType)
	isTextUnmarshaler := t.Implements(textUnmarshalerType) || ptrT.Implements(textUnmarshalerType)

	// Handle slices and arrays directly so schema generation neither mutates nor
	// reads Huma's process-wide DefaultArrayNullable global.
	if (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) &&
		t.Elem().Kind() != reflect.Uint8 &&
		!isSchemaProvider && !isTextUnmarshaler {
		s := &huma.Schema{
			Type:     huma.TypeArray,
			Nullable: false,
			Items:    r.Schema(t.Elem(), true, t.Name()+"Item"),
		}
		if t.Kind() == reflect.Array {
			length := t.Len()
			s.MinItems = &length
			s.MaxItems = &length
		}
		if t.Implements(schemaTransformerType) || ptrT.Implements(schemaTransformerType) {
			if transformer, ok := reflect.TypeAssert[huma.SchemaTransformer](reflect.New(t)); ok {
				s = transformer.TransformSchema(r, s)
				s.PrecomputeMessages()
			}
		}
		return s
	}

	getsRef := t.Kind() == reflect.Struct && t != timeType && !isSchemaProvider && !isTextUnmarshaler
	var name string
	if getsRef {
		name = r.namer(origType, hint)
		if s, ok := r.schemas[name]; ok {
			if r.seen[t] {
				if allowRef {
					return &huma.Schema{Ref: r.prefix + name}
				}
				return s
			}
			if t.Name() != "" {
				panic(fmt.Errorf("duplicate name: %s, new type: %s, existing type: %s", name, t, r.types[name]))
			}
			base := name
			for i := 1; ; i++ {
				name = base + strconv.Itoa(i)
				if _, exists := r.schemas[name]; !exists {
					break
				}
			}
		}
		// Register before recursing so self-referential structs resolve to a ref.
		r.schemas[name] = &huma.Schema{}
		r.types[name] = t
		r.seen[t] = true
	}

	s := huma.SchemaFromType(r, origType)
	if getsRef {
		r.schemas[name] = s
		if allowRef {
			return &huma.Schema{Ref: r.prefix + name}
		}
	}
	return s
}

func (r *apiSchemaRegistry) SchemaFromRef(ref string) *huma.Schema {
	if !strings.HasPrefix(ref, r.prefix) {
		return nil
	}
	return r.schemas[ref[len(r.prefix):]]
}

func (r *apiSchemaRegistry) TypeFromRef(ref string) reflect.Type {
	if !strings.HasPrefix(ref, r.prefix) {
		return nil
	}
	return r.types[ref[len(r.prefix):]]
}

func (r *apiSchemaRegistry) Map() map[string]*huma.Schema {
	return r.schemas
}

func (r *apiSchemaRegistry) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.schemas, json.Deterministic(true))
}

func (r *apiSchemaRegistry) MarshalYAML() (any, error) {
	return r.schemas, nil
}

func (r *apiSchemaRegistry) RegisterTypeAlias(t reflect.Type, alias reflect.Type) {
	r.aliases[t] = alias
}

// NewOfflineServer builds a Server for offline document generation only: it
// never binds a socket or serves a request, so its API key is a fixed
// placeholder rather than anything meaningful. NewServer refuses an empty
// key, so every offline caller (OpenAPIYAML, `docbank openapi`) must
// go through here instead of reintroducing a keyless Deps of its own.
func NewOfflineServer() *Server {
	cfg := config.Default()
	cfg.Server.APIKey = "openapi-render-only"
	return NewServer(Deps{Cfg: cfg})
}

// OpenAPIYAML renders the API contract without binding a socket or opening
// a vault: handlers are registered but never invoked. `docbank openapi`
// (and doc tooling) call this offline.
func OpenAPIYAML() ([]byte, error) {
	doc := NewOfflineServer().API().OpenAPI()
	// Lifecycle operations belong in the generated daemon client, but stay out
	// of the running server's public documentation.
	doc.AddOperation(&huma.Operation{OperationID: "health", Method: http.MethodGet, Path: "/health",
		Responses: map[string]*huma.Response{"200": {Description: "Daemon health", Content: map[string]*huma.MediaType{jsonMediaType: {Schema: huma.SchemaFromType(doc.Components.Schemas, reflect.TypeFor[struct {
			Status        string `json:"status"`
			Version       string `json:"version"`
			UptimeSeconds int64  `json:"uptime_seconds"`
		}]())}}}}})
	doc.AddOperation(&huma.Operation{OperationID: "shutdownDaemon", Method: http.MethodPost, Path: "/api/daemon/shutdown",
		Parameters: []*huma.Param{{Name: "X-Docbank-Daemon-Token", In: "header", Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses:  map[string]*huma.Response{"202": {Description: "Shutdown accepted"}}})
	doc.AddOperation(&huma.Operation{OperationID: "challengeDaemon", Method: http.MethodGet, Path: config.DaemonChallengePath,
		Parameters: []*huma.Param{{Name: "nonce", In: openAPIQueryLocation, Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{"200": {Description: "Daemon ownership proof", Content: map[string]*huma.MediaType{jsonMediaType: {Schema: huma.SchemaFromType(doc.Components.Schemas, reflect.TypeFor[struct {
			Proof           string                     `json:"proof"`
			Exclusions      config.DaemonKeyExclusions `json:"exclusions"`
			ExclusionsProof string                     `json:"exclusions_proof"`
		}]())}}}}})
	doc.AddOperation(&huma.Operation{OperationID: "challengeAPIKey", Method: http.MethodGet, Path: config.DaemonKeyChallengePath,
		Parameters: []*huma.Param{{Name: "nonce", In: openAPIQueryLocation, Required: true, Schema: &huma.Schema{Type: openAPIStringType}}},
		Responses: map[string]*huma.Response{"200": {Description: "API key possession proof", Content: map[string]*huma.MediaType{jsonMediaType: {Schema: huma.SchemaFromType(doc.Components.Schemas, reflect.TypeFor[struct {
			Proof string `json:"proof"`
		}]())}}}}})
	// The in-module Go client shares the API's wire types. Do not generate a
	// second copy with different UUID, time, or optional-field representations.
	registry := doc.Components.Schemas
	for name, schema := range registry.Map() {
		typ := registry.TypeFromRef("#/components/schemas/" + name)
		if typ == nil {
			continue
		}
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if !strings.HasPrefix(typ.PkgPath(), "go.kenn.io/docbank/") || !token.IsExported(typ.Name()) ||
			typ.Implements(reflect.TypeFor[huma.SchemaProvider]()) || reflect.PointerTo(typ).Implements(reflect.TypeFor[huma.SchemaProvider]()) {
			continue
		}
		if schema.Extensions == nil {
			schema.Extensions = make(map[string]any)
		}
		name, _, _ := strings.Cut(typ.String(), ".")
		schema.Extensions["x-go-type"] = name + "." + typ.Name()
		schema.Extensions["x-go-type-import"] = struct {
			Path string `json:"path"`
			Name string `json:"name"`
		}{typ.PkgPath(), name}
	}
	// The patch decoder tracks presence separately, while clients send the
	// public optional-field request type with the same wire representation.
	patch := registry.Map()["UpdateSavedQueryRequest"]
	patch.Extensions = map[string]any{
		"x-go-type": "api.SavedQueryPatch",
		"x-go-type-import": struct {
			Path string `json:"path"`
			Name string `json:"name"`
		}{"go.kenn.io/docbank/internal/api", "api"},
	}
	out, err := doc.YAML()
	if err != nil {
		return nil, fmt.Errorf("rendering OpenAPI document: %w", err)
	}
	return out, nil
}

// The redaction library's generic names (notably Recipe) overlap other PDF APIs.
func apiSchemaName(t reflect.Type, hint string) string {
	name := huma.DefaultSchemaNamer(t, hint)
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	if t.PkgPath() == "go.kenn.io/docbank/document/redaction" {
		return "PDFRedaction" + name
	}
	return name
}
