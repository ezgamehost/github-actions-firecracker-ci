package config

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"go.yaml.in/yaml/v3"
)

//go:embed schema.json
var schemaJSON string

var loadSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	const resource = "file:///schema.json"
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(schemaJSON))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	if err := compiler.AddResource(resource, doc); err != nil {
		return nil, err
	}
	return compiler.Compile(resource)
})

// Load checks one configuration document offline. Only the YAML file is opened.
func Load(path string) (Config, error) {
	data, err := readFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read configuration: %w", err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		return Config{}, errors.New("expected a nonempty, valid YAML document")
	}
	if err := decoder.Decode(&yaml.Node{}); err != io.EOF {
		return Config{}, errors.New("expected exactly one YAML document")
	}

	value, err := schemaValue(doc.Content[0])
	if err != nil {
		return Config{}, err
	}
	schema, err := loadSchema()
	if err != nil {
		return Config{}, fmt.Errorf("compile configuration schema: %w", err)
	}
	if err := schema.Validate(value); err != nil {
		return Config{}, schemaError(err)
	}

	var cfg Config
	if err := doc.Decode(&cfg); err != nil {
		return Config{}, errors.New("configuration integer or poll_interval out of range")
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func readFile(path string) ([]byte, error) {
	const limit = 1 << 20
	// Check before opening so a FIFO cannot stall startup. Still bound the read
	// in case the file grows or its reported size is inaccurate.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	if info.Size() > limit {
		return nil, errors.New("file exceeds 1 MiB")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if len(data) > limit {
		return nil, errors.New("file exceeds 1 MiB")
	}
	return data, err
}

// Validate before decoding into Config. YAML's typed decoder can coerce a number
// to a string, or interpret an ID with a leading zero as octal. Disallow aliases
// and merge keys so each choice is made explicitly and exactly once.
func schemaValue(node *yaml.Node) (any, error) {
	if node.Anchor != "" || node.Style&yaml.TaggedStyle != 0 {
		return nil, fmt.Errorf("line %d: YAML anchors and tags are not supported", node.Line)
	}
	switch node.Tag {
	case "!!map":
		return schemaObject(node)
	case "!!seq":
		items := make([]any, len(node.Content))
		for index, child := range node.Content {
			value, err := schemaValue(child)
			if err != nil {
				return nil, err
			}
			items[index] = value
		}
		return items, nil
	case "!!str":
		return node.Value, nil
	case "!!int":
		number, err := strconv.ParseInt(node.Value, 10, 64)
		if err == nil && strconv.FormatInt(number, 10) == node.Value {
			return number, nil
		}
	}
	return nil, fmt.Errorf("line %d: expected a string or decimal integer", node.Line)
}

func schemaObject(node *yaml.Node) (map[string]any, error) {
	object := make(map[string]any, len(node.Content)/2)
	for index := 0; index < len(node.Content); index += 2 {
		key := node.Content[index]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || key.Anchor != "" ||
			key.Style&yaml.TaggedStyle != 0 {
			return nil, fmt.Errorf("line %d: expected a string key", key.Line)
		}
		if _, exists := object[key.Value]; exists {
			return nil, fmt.Errorf("line %d: duplicate key", key.Line)
		}
		value, err := schemaValue(node.Content[index+1])
		if err != nil {
			return nil, err
		}
		object[key.Value] = value
	}
	return object, nil
}

// The validator's default error text may quote a value pasted into a secret field.
func schemaError(err error) error {
	problem, ok := errors.AsType[*jsonschema.ValidationError](err)
	if !ok {
		return errors.New("invalid configuration")
	}
	for len(problem.Causes) > 0 {
		problem = problem.Causes[0]
	}
	path := strings.Join(append([]string{"config"}, problem.InstanceLocation...), ".")
	switch cause := problem.ErrorKind.(type) {
	case *kind.Required:
		return fmt.Errorf("%s: missing %s", path, strings.Join(cause.Missing, ", "))
	case *kind.AdditionalProperties:
		return fmt.Errorf("%s: unknown field %q", path, cause.Properties[0])
	case *kind.Type:
		return fmt.Errorf("%s: expected %s", path, strings.Join(cause.Want, " or "))
	case *kind.FalseSchema:
		return fmt.Errorf("%s: field not allowed in this mode", path)
	case *kind.OneOf:
		return fmt.Errorf("%s: choose exactly one option", path)
	case *kind.Minimum:
		return fmt.Errorf("%s: must be at least %s", path, cause.Want.RatString())
	case *kind.Maximum:
		return fmt.Errorf("%s: must be at most %s", path, cause.Want.RatString())
	case *kind.UniqueItems:
		return fmt.Errorf("%s: duplicate entries", path)
	case *kind.Format:
		return fmt.Errorf("%s: invalid %s", path, cause.Want)
	default:
		return fmt.Errorf("%s: invalid configuration value", path)
	}
}
