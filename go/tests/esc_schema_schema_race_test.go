// Copyright 2026, Pulumi Corporation. All rights reserved.

package tests

import (
	"encoding/json"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pulumi/pulumi-cloud-sdk/go/apitype"
)

func parseEscSchema(t *testing.T, text string) *apitype.EscSchemaSchema {
	t.Helper()

	var s apitype.EscSchemaSchema
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return &s
}

func runConcurrently(f func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			f()
		})
	}
	close(start)
	wg.Wait()
}

func TestEscSchemaSchemaCompile_Concurrent(t *testing.T) {
	t.Parallel()

	s := parseEscSchema(t, `{
		"$defs": {"aud": {"type": "string", "minLength": 1}},
		"type": "object",
		"properties": {"audience": {"$ref": "#/$defs/aud"}, "token": {"type": "string"}},
		"rotateOnly": ["token"],
		"minProperties": 1
	}`)

	runConcurrently(func() {
		if err := s.Compile(); err != nil {
			t.Errorf("compile: %v", err)
			return
		}
		if s.GetMinProperties() == nil {
			t.Error("minProperties is not compiled")
		}
		if ref := s.Properties["audience"].GetRef(); ref == nil || ref.GetMinLength() == nil {
			t.Error("audience $ref is not compiled")
		}
		if !s.Properties["token"].IsRotateOnly() {
			t.Error("token is not rotate-only")
		}
	})
}

func TestEscSchemaSchemaMarshal_ConcurrentWithCompile(t *testing.T) {
	t.Parallel()

	s := parseEscSchema(t, `{
		"type": "object",
		"properties": {"user": {"type": "string"}, "password": {"type": "string"}},
		"rotateOnly": ["user", "password"]
	}`)

	var i atomic.Int32
	runConcurrently(func() {
		if i.Add(1)%2 == 0 {
			if err := s.Compile(); err != nil {
				t.Errorf("compile: %v", err)
			}
			return
		}
		if _, err := json.Marshal(s); err != nil {
			t.Errorf("marshal: %v", err)
		}
	})
}

// The ESC evaluator wraps a rotator's shared state schema in a new OneOf on every evaluation.
func TestEscSchemaSchemaCompile_ConcurrentRootsShareChild(t *testing.T) {
	t.Parallel()

	child := parseEscSchema(t, `{
		"type": "object",
		"properties": {
			"login": {
				"type": "object",
				"properties": {"user": {"type": "string", "minLength": 1}},
				"rotateOnly": ["user"]
			}
		},
		"rotateOnly": ["login"],
		"minProperties": 1
	}`)

	runConcurrently(func() {
		root := &apitype.EscSchemaSchema{
			OneOf: []*apitype.EscSchemaSchema{
				child,
				{Type: "null"},
			},
		}
		if err := root.Compile(); err != nil {
			t.Errorf("compile: %v", err)
			return
		}
		if child.GetMinProperties() == nil {
			t.Error("shared child is not compiled")
		}
		login := child.Properties["login"]
		if !login.IsRotateOnly() {
			t.Error("login is not rotate-only")
		}
		if user := login.Properties["user"]; !user.IsRotateOnly() || user.GetMinLength() == nil {
			t.Error("login.user is not rotate-only and compiled")
		}
	})
}

// Goroutines enter the same cycle at different nodes, so holding one node's lock while taking the
// next would deadlock.
func TestEscSchemaSchemaCompile_ConcurrentCycle(t *testing.T) {
	t.Parallel()

	for range 100 {
		schemas := make([]*apitype.EscSchemaSchema, 3)
		for i := range schemas {
			schemas[i] = &apitype.EscSchemaSchema{
				Type:          "object",
				MinProperties: "1",
				RotateOnly:    []string{"next"},
			}
		}
		for i, s := range schemas {
			s.Properties = map[string]*apitype.EscSchemaSchema{
				"next": schemas[(i+1)%len(schemas)],
				"leaf": {
					Type:      "string",
					MinLength: "1",
				},
			}
		}

		var wg sync.WaitGroup
		for _, s := range schemas {
			wg.Go(func() {
				if err := s.Compile(); err != nil {
					t.Errorf("compile: %v", err)
					return
				}
				p := s
				for range len(schemas) + 1 {
					p = p.Properties["next"]
					if !p.IsRotateOnly() || p.GetMinProperties() == nil {
						t.Error("schema in the cycle is not rotate-only and compiled")
					}
					if p.Properties["leaf"].GetMinLength() == nil {
						t.Error("leaf in the cycle is not compiled")
					}
				}
			})
		}
		wg.Wait()
	}
}

func TestEscSchemaSchemaCompile_CompilesEveryChild(t *testing.T) {
	t.Parallel()

	s := parseEscSchema(t, `{
		"anyOf": [{"minLength": 1}],
		"oneOf": [{"minLength": 1}],
		"prefixItems": [{"minLength": 1}],
		"items": {"minLength": 1},
		"additionalProperties": {"minLength": 1},
		"properties": {"p": {"minLength": 1}}
	}`)
	if err := s.Compile(); err != nil {
		t.Fatalf("compile: %v", err)
	}

	for name, child := range map[string]*apitype.EscSchemaSchema{
		"anyOf":                s.AnyOf[0],
		"oneOf":                s.OneOf[0],
		"prefixItems":          s.PrefixItems[0],
		"items":                s.Items,
		"additionalProperties": s.AdditionalProperties,
		"properties":           s.Properties["p"],
	} {
		if child.GetMinLength() == nil {
			t.Errorf("%s is not compiled", name)
		}
	}
}

func TestEscSchemaSchemaCompile_ErrorIsNotCached(t *testing.T) {
	t.Parallel()

	s := parseEscSchema(t, `{"properties": {"foo": {"$ref": "#/$defs/missing"}}}`)
	for range 2 {
		if err := s.Compile(); err == nil {
			t.Fatal("expected an unknown subschema error")
		}
	}
}

// The rotate-only copy lists every field by hand, so a field added to the IDL can be missed.
func TestEscSchemaSchemaCompile_RotateOnlyCopyKeepsEveryField(t *testing.T) {
	t.Parallel()

	const text = `{
		"always": true, "never": true,
		"$defs": {"d": {"type": "string"}}, "$ref": "#/$defs/d",
		"anyOf": [{"type": "string"}], "oneOf": [{"type": "string"}], "prefixItems": [{"type": "string"}],
		"items": {"type": "string"}, "additionalProperties": {"type": "string"},
		"properties": {"p": {"type": "string"}},
		"type": "object", "const": 1, "enum": [2],
		"multipleOf": 1, "maximum": 2, "exclusiveMaximum": 3, "minimum": 4, "exclusiveMinimum": 5,
		"maxLength": 6, "minLength": 7, "pattern": "a", "maxItems": 8, "minItems": 9, "uniqueItems": true,
		"maxProperties": 10, "minProperties": 11,
		"required": ["p"], "dependentRequired": {"p": ["p"]},
		"title": "b", "description": "c", "default": 12, "deprecated": true, "examples": [13],
		"secret": true, "rotateOnly": ["p"]
	}`
	original := parseEscSchema(t, text)
	root := &apitype.EscSchemaSchema{
		Defs:       map[string]*apitype.EscSchemaSchema{"d": {Type: "string"}},
		Properties: map[string]*apitype.EscSchemaSchema{"x": original},
		RotateOnly: []string{"x"},
	}
	if err := root.Compile(); err != nil {
		t.Fatalf("compile: %v", err)
	}

	result := root.Properties["x"]
	if result == original || !result.IsRotateOnly() {
		t.Fatal("expected a rotate-only copy")
	}

	want := reflect.ValueOf(original).Elem()
	got := reflect.ValueOf(result).Elem()
	for i := range want.NumField() {
		field := want.Type().Field(i)
		if field.IsExported() && want.Field(i).IsZero() {
			t.Errorf("the test schema does not set %s", field.Name)
		}
		switch field.Name {
		case "mu", "complete", "rotateOnly":
		case "AnyOf", "OneOf", "PrefixItems", "Items", "AdditionalProperties", "Properties", "ref":
			if got.Field(i).IsZero() {
				t.Errorf("the copy drops %s", field.Name)
			}
		case "compiled":
			if !got.Field(i).Bool() {
				t.Error("the copy is not marked compiled")
			}
		default:
			if field.IsExported() {
				if !reflect.DeepEqual(got.Field(i).Interface(), want.Field(i).Interface()) {
					t.Errorf("the copy changes %s", field.Name)
				}
			} else if got.Field(i).Pointer() != want.Field(i).Pointer() {
				t.Errorf("the copy changes %s", field.Name)
			}
		}
	}
}
