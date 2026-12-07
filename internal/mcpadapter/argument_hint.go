package mcpadapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// genericArgumentsMessage is the shared invalid_arguments text that names no field.
var genericArgumentsMessage = invalidArguments().Message

var (
	schemaFieldPath  = regexp.MustCompile(`/properties/([A-Za-z0-9_]+)`)
	schemaMissing    = regexp.MustCompile(`missing properties: \[([^\]]*)\]`)
	schemaFieldName  = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	schemaUnexpected = "unexpected additional properties"
)

// fieldDiagnostic names one rejected argument and what it must be.
func fieldDiagnostic(field, want string) *Diagnostic {
	return &Diagnostic{Code: "invalid_arguments", Message: field + " must be " + want + ".", Action: "Correct " + field + " and call again. No request was sent.", Details: map[string]any{"field": field}}
}

// explainInvalidArguments turns the generic invalid_arguments diagnostic into
// one that names the failing field, by checking the arguments against the
// tool's declared input schema. Messages are built from the schema, never from
// the submitted values. Other errors, and arguments the schema accepts
// (rejected for a reason the schema cannot express), are returned unchanged.
func explainInvalidArguments(err error, schema map[string]any, raw json.RawMessage) error {
	var d *Diagnostic
	if !errors.As(err, &d) || d.Code != "invalid_arguments" || d.Message != genericArgumentsMessage || d.Details != nil || schema == nil {
		return err
	}
	// The handler has already removed the connector selectors from raw.
	schema = maps.Clone(schema)
	if properties, ok := schema["properties"].(map[string]any); ok {
		properties = maps.Clone(properties)
		delete(properties, "project")
		delete(properties, "as_worker")
		schema["properties"] = properties
	}
	if required, ok := schema["required"].([]string); ok {
		schema["required"] = slices.DeleteFunc(slices.Clone(required), func(name string) bool { return name == "project" || name == "as_worker" })
	}
	data, marshalErr := json.Marshal(schema)
	if marshalErr != nil {
		return err
	}
	var parsed jsonschema.Schema
	if json.Unmarshal(data, &parsed) != nil {
		return err
	}
	resolved, resolveErr := parsed.Resolve(nil)
	if resolveErr != nil {
		return err
	}
	var instance any = map[string]any{}
	if len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &instance) != nil {
		return err
	}
	problem := resolved.Validate(instance)
	if problem == nil {
		return err
	}
	text := problem.Error()
	path := schemaFieldPath.FindAllStringSubmatch(text, -1)
	switch {
	case len(path) > 0:
		names := make([]string, 0, len(path))
		property := map[string]any(schema)
		for _, match := range path {
			next, _ := property["properties"].(map[string]any)
			if items, ok := property["items"].(map[string]any); ok && next == nil {
				next, _ = items["properties"].(map[string]any)
			}
			property, _ = next[match[1]].(map[string]any)
			names = append(names, match[1])
			if property == nil {
				break
			}
		}
		field := strings.Join(names, ".")
		if property == nil {
			return &Diagnostic{Code: "invalid_arguments", Message: field + " is invalid.", Action: d.Action, Details: map[string]any{"field": field}}
		}
		return fieldDiagnostic(field, describeSchemaField(property))
	case schemaMissing.MatchString(text):
		var fields []string
		for _, name := range strings.Split(schemaMissing.FindStringSubmatch(text)[1], ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`)
			if schemaFieldName.MatchString(name) {
				fields = append(fields, name)
			}
		}
		if len(fields) == 0 {
			return err
		}
		return &Diagnostic{Code: "invalid_arguments", Message: strings.Join(fields, ", ") + " is required.", Action: "Add the required field and call again. No request was sent.", Details: map[string]any{"field": fields[0], "missing": fields}}
	case strings.Contains(text, schemaUnexpected):
		return &Diagnostic{Code: "invalid_arguments", Message: "An undeclared field was sent.", Action: "Use only the fields in this tool's input schema. No request was sent.", Details: map[string]any{"reason": "undeclared_field"}}
	}
	return err
}

// describeSchemaField states one declared property's constraints in words.
func describeSchemaField(p map[string]any) string {
	kind, _ := p["type"].(string)
	parts := []string{}
	switch kind {
	case "integer", "number":
		min, hasMin := p["minimum"]
		max, hasMax := p["maximum"]
		switch {
		case hasMin && hasMax:
			parts = append(parts, fmt.Sprintf("an %s from %v through %v", kind, min, max))
		case hasMin:
			parts = append(parts, fmt.Sprintf("an %s of at least %v", kind, min))
		case hasMax:
			parts = append(parts, fmt.Sprintf("an %s of at most %v", kind, max))
		default:
			parts = append(parts, "an "+kind)
		}
	case "":
		parts = append(parts, "a valid value")
	default:
		parts = append(parts, "a "+kind)
	}
	if values, ok := p["enum"].([]string); ok {
		parts = append(parts, "one of "+strings.Join(values, ", "))
	}
	if pattern, ok := p["pattern"].(string); ok {
		parts = append(parts, "matching "+pattern)
	}
	minLength, hasMinLength := p["minLength"]
	maxLength, hasMaxLength := p["maxLength"]
	if hasMinLength && hasMaxLength && fmt.Sprint(minLength) == fmt.Sprint(maxLength) {
		parts = append(parts, fmt.Sprintf("exactly %v characters long", minLength))
	} else if hasMaxLength {
		parts = append(parts, fmt.Sprintf("at most %v characters long", maxLength))
	}
	if kind == "array" {
		if maxItems, ok := p["maxItems"]; ok {
			parts = append(parts, fmt.Sprintf("with at most %v items", maxItems))
		}
	}
	return strings.Join(parts, ", ")
}
