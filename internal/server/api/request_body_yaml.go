package api

import (
	"bytes"
	"errors"
	"regexp"
	"strconv"

	"gopkg.in/yaml.v3"
)

// decodeYAMLBodyStrictly reads a YAML request body into dest as strictly as
// the JSON request body rules read JSON: a key dest does not declare
// (KnownFields), a key stated twice or a value of the wrong type is refused
// (refused) with its path, in the same path grammar (object keys joined by
// ".", list items as "[i]"). err is a body that is not YAML at all.
func decodeYAMLBodyStrictly(raw []byte, dest any) (field jsonFieldError, refused bool, err error) {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	err = decoder.Decode(dest)
	var typeErr *yaml.TypeError
	if err == nil || !errors.As(err, &typeErr) || len(typeErr.Errors) == 0 {
		return jsonFieldError{}, false, err
	}
	var root yaml.Node
	if yaml.Unmarshal(raw, &root) != nil {
		return jsonFieldError{}, false, err
	}
	if field, ok := yamlFieldError(&root, typeErr.Errors[0]); ok {
		return field, true, nil
	}
	return jsonFieldError{}, false, err
}

// The messages yaml.v3 gives a TypeError entry for an unknown field, a
// duplicated key and a value of the wrong type. Reading them is the adapter
// boundary of the YAML library, which has no typed error per entry (ADR
// 0067, boundary classification); an entry that matches none is not mapped.
var (
	yamlUnknownField = regexp.MustCompile(`^line (\d+): field (.+) not found in type `)
	yamlDuplicateKey = regexp.MustCompile(`^line (\d+): mapping key "(.+)" already defined at line \d+$`)
	yamlWrongType    = regexp.MustCompile("^line (\\d+): cannot unmarshal !!\\w+ `.*` into (.+)$")
)

// yamlFieldError maps one TypeError entry onto the key or value it names,
// found by its line in the document.
func yamlFieldError(root *yaml.Node, entry string) (jsonFieldError, bool) {
	if match := yamlUnknownField.FindStringSubmatch(entry); match != nil {
		path, ok := yamlKeyPath(root, atoi(match[1]), match[2])
		return jsonFieldError{Field: path, Unknown: true}, ok
	}
	if match := yamlDuplicateKey.FindStringSubmatch(entry); match != nil {
		path, ok := yamlKeyPath(root, atoi(match[1]), match[2])
		return jsonFieldError{Field: path, Duplicate: true}, ok
	}
	if match := yamlWrongType.FindStringSubmatch(entry); match != nil {
		path, ok := yamlValuePath(root, atoi(match[1]))
		return jsonFieldError{Field: path, Expected: yamlExpectedType(match[2])}, ok
	}
	return jsonFieldError{}, false
}

// yamlKeyPath is the path of the mapping key named key on line; with a
// duplicated key, the last statement on that line.
func yamlKeyPath(root *yaml.Node, line int, key string) (string, bool) {
	var found string
	walkYAML(root, "", func(path string, keyNode, _ *yaml.Node) {
		if keyNode != nil && keyNode.Line == line && keyNode.Value == key {
			found = path
		}
	})
	return found, found != ""
}

// yamlValuePath is the path of the scalar value on line.
func yamlValuePath(root *yaml.Node, line int) (string, bool) {
	var found string
	walkYAML(root, "", func(path string, _, value *yaml.Node) {
		if found == "" && value.Kind == yaml.ScalarNode && value.Line == line && path != "" {
			found = path
		}
	})
	return found, found != ""
}

// walkYAML visits every value of the document with its path and, for a
// mapping value, its key node.
func walkYAML(node *yaml.Node, path string, visit func(path string, key, value *yaml.Node)) {
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			walkYAML(child, path, visit)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			at := joinFieldPath(path, key.Value)
			visit(at, key, value)
			walkYAML(value, at, visit)
		}
	case yaml.SequenceNode:
		for i, child := range node.Content {
			at := path + "[" + strconv.Itoa(i) + "]"
			visit(at, nil, child)
			walkYAML(child, at, visit)
		}
	}
}

// yamlExpectedType names the JSON type a Go type named in a yaml.v3 message
// decodes from, as REQUEST_FIELD_TYPE states it.
func yamlExpectedType(goType string) string {
	switch goType {
	case "bool", "*bool":
		return "boolean"
	case "string", "*string":
		return "string"
	case "int", "int64", "int32", "uint", "uint64", "float64", "*int":
		return "number"
	}
	if len(goType) > 1 && goType[:2] == "[]" {
		return "array"
	}
	return "object"
}

func atoi(text string) int {
	n, _ := strconv.Atoi(text)
	return n
}
