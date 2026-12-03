// Package crdschema turns the pinned CustomResourceDefinition schemas of AEP
// and OpenChoreo into Terraform schemas and converts values between Terraform
// and the Kubernetes JSON form of an object's spec.
//
// The CRDs are vendored under crds/ so the provider declares exactly which API
// versions it was built and tested against; scripts/sync-crds.sh refreshes
// them from a checked-out AEP repository and the pinned OpenChoreo tag.
package crdschema

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

//go:embed crds/aep/*.yaml crds/openchoreo/*.yaml
var crdFS embed.FS

// Validation is one x-kubernetes-validations entry.
type Validation struct {
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

// Node is the subset of a structural OpenAPI v3 schema the provider uses.
type Node struct {
	Type                 string           `json:"type"`
	Description          string           `json:"description"`
	Properties           map[string]*Node `json:"properties"`
	Items                *Node            `json:"items"`
	AdditionalProperties *Node            `json:"-"`
	RawAdditional        json.RawMessage  `json:"additionalProperties"`
	Required             []string         `json:"required"`
	Enum                 []any            `json:"enum"`
	Default              any              `json:"default"`
	Format               string           `json:"format"`
	Pattern              string           `json:"pattern"`
	MinLength            *int64           `json:"minLength"`
	MaxLength            *int64           `json:"maxLength"`
	Minimum              *float64         `json:"minimum"`
	Maximum              *float64         `json:"maximum"`
	MinItems             *int64           `json:"minItems"`
	MaxItems             *int64           `json:"maxItems"`
	ListType             string           `json:"x-kubernetes-list-type"`
	PreserveUnknown      bool             `json:"x-kubernetes-preserve-unknown-fields"`
	Validations          []Validation     `json:"x-kubernetes-validations"`

	// Derived after parsing.

	// JSONName is the key of this node in its parent object.
	JSONName string `json:"-"`
	// TFName is the Terraform attribute name derived from JSONName.
	TFName string `json:"-"`
	// Immutable is set when the CRD forbids changing the value once set
	// (CEL `self == oldSelf` on the node or an ancestor).
	Immutable bool `json:"-"`
	// ImmutableMessage is the CRD's own explanation of the rule.
	ImmutableMessage string `json:"-"`
}

// Kind is a parsed CRD version.
type Kind struct {
	Group      string
	Version    string
	Kind       string
	Plural     string
	Namespaced bool
	Spec       *Node
	// Rules are the CEL rules declared directly on spec; they are surfaced in
	// documentation and enforced server-side, the provider does not evaluate
	// CEL itself.
	Rules []Validation
}

// APIVersion returns group/version.
func (k *Kind) APIVersion() string { return k.Group + "/" + k.Version }

type crdDoc struct {
	Spec struct {
		Group string `json:"group"`
		Scope string `json:"scope"`
		Names struct {
			Kind   string `json:"kind"`
			Plural string `json:"plural"`
		} `json:"names"`
		Versions []struct {
			Name    string `json:"name"`
			Storage bool   `json:"storage"`
			Schema  struct {
				OpenAPIV3Schema struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"openAPIV3Schema"`
			} `json:"schema"`
		} `json:"versions"`
	} `json:"spec"`
}

var registry = map[string]*Kind{}

func init() {
	for _, dir := range []string{"crds/aep", "crds/openchoreo"} {
		entries, err := fs.ReadDir(crdFS, dir)
		if err != nil {
			panic(err)
		}
		for _, e := range entries {
			raw, err := crdFS.ReadFile(path.Join(dir, e.Name()))
			if err != nil {
				panic(err)
			}
			k, err := ParseCRD(raw)
			if err != nil {
				panic(fmt.Sprintf("%s: %v", e.Name(), err))
			}
			registry[k.Group+"/"+k.Kind] = k
		}
	}
}

// Lookup returns a vendored kind by group and kind name.
func Lookup(group, kind string) *Kind {
	k, ok := registry[group+"/"+kind]
	if !ok {
		panic("crdschema: unknown kind " + group + "/" + kind)
	}
	return k
}

// Kinds lists vendored kinds sorted by group/kind.
func Kinds() []*Kind {
	keys := make([]string, 0, len(registry))
	for k := range registry {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*Kind, 0, len(keys))
	for _, k := range keys {
		out = append(out, registry[k])
	}
	return out
}

// ParseCRD parses a CRD document (YAML or JSON) and returns its storage
// version's spec schema.
func ParseCRD(raw []byte) (*Kind, error) {
	js, err := yaml.YAMLToJSON(raw)
	if err != nil {
		return nil, err
	}
	var doc crdDoc
	if err := json.Unmarshal(js, &doc); err != nil {
		return nil, err
	}
	for _, v := range doc.Spec.Versions {
		if !v.Storage {
			continue
		}
		specRaw, ok := v.Schema.OpenAPIV3Schema.Properties["spec"]
		if !ok {
			return nil, fmt.Errorf("version %s has no spec schema", v.Name)
		}
		spec := &Node{}
		if err := json.Unmarshal(specRaw, spec); err != nil {
			return nil, err
		}
		if err := spec.finish("spec", false, ""); err != nil {
			return nil, err
		}
		k := &Kind{
			Group:      doc.Spec.Group,
			Version:    v.Name,
			Kind:       doc.Spec.Names.Kind,
			Plural:     doc.Spec.Names.Plural,
			Namespaced: doc.Spec.Scope == "Namespaced",
			Spec:       spec,
		}
		for _, r := range spec.Validations {
			if r.Rule != "self == oldSelf" {
				k.Rules = append(k.Rules, r)
			}
		}
		return k, nil
	}
	return nil, fmt.Errorf("no storage version")
}

func (n *Node) finish(jsonName string, parentImmutable bool, parentMessage string) error {
	n.JSONName = jsonName
	n.TFName = TFName(jsonName)
	n.Immutable, n.ImmutableMessage = parentImmutable, parentMessage
	for _, v := range n.Validations {
		if strings.TrimSpace(v.Rule) == "self == oldSelf" {
			n.Immutable = true
			n.ImmutableMessage = v.Message
		}
	}
	if len(n.RawAdditional) > 0 && string(n.RawAdditional) != "true" && string(n.RawAdditional) != "false" {
		n.AdditionalProperties = &Node{}
		if err := json.Unmarshal(n.RawAdditional, n.AdditionalProperties); err != nil {
			return fmt.Errorf("%s: additionalProperties: %w", jsonName, err)
		}
		if err := n.AdditionalProperties.finish(jsonName, n.Immutable, n.ImmutableMessage); err != nil {
			return err
		}
	}
	if n.Items != nil {
		if err := n.Items.finish(jsonName, n.Immutable, n.ImmutableMessage); err != nil {
			return err
		}
	}
	for name, p := range n.Properties {
		if err := p.finish(name, n.Immutable, n.ImmutableMessage); err != nil {
			return err
		}
	}
	return nil
}

// IsRequired reports whether name is required in n.
func (n *Node) IsRequired(name string) bool {
	for _, r := range n.Required {
		if r == name {
			return true
		}
	}
	return false
}

// Opaque reports whether the node is free-form JSON that the provider keeps as
// a JSON string: a schemaless value, an object that preserves unknown fields
// without declaring properties, or a map whose values are opaque.
func (n *Node) Opaque() bool {
	if n.Type == "" {
		return true
	}
	if n.Type == "object" && len(n.Properties) == 0 {
		if n.PreserveUnknown {
			return true
		}
		if n.AdditionalProperties != nil && n.AdditionalProperties.Opaque() {
			return true
		}
		if n.AdditionalProperties == nil {
			return true
		}
	}
	return false
}

// SortedProperties returns property names sorted for deterministic output.
func (n *Node) SortedProperties() []string {
	out := make([]string, 0, len(n.Properties))
	for k := range n.Properties {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Child returns the property with the given JSON path (dot separated).
func (n *Node) Child(path string) *Node {
	cur := n
	for _, p := range strings.Split(path, ".") {
		if cur == nil {
			return nil
		}
		cur = cur.Properties[p]
	}
	return cur
}

// MarkImmutable marks the node at path and its descendants immutable.
func (n *Node) MarkImmutable(path, message string) {
	c := n.Child(path)
	if c == nil {
		panic("crdschema: no field " + path)
	}
	c.setImmutable(message)
}

func (n *Node) setImmutable(message string) {
	n.Immutable = true
	if n.ImmutableMessage == "" {
		n.ImmutableMessage = message
	}
	for _, p := range n.Properties {
		p.setImmutable(message)
	}
	if n.Items != nil {
		n.Items.setImmutable(message)
	}
	if n.AdditionalProperties != nil {
		n.AdditionalProperties.setImmutable(message)
	}
}

// Rename sets the Terraform name of the field at path, for JSON names that
// Terraform reserves (such as "provider" at the top level of a resource).
func (n *Node) Rename(path, tfName string) {
	c := n.Child(path)
	if c == nil {
		panic("crdschema: no field " + path)
	}
	c.TFName = tfName
}
