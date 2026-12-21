// SPDX-License-Identifier: MIT

package provider

import (
	"fmt"
	"maps"
	"slices"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	catalogue "github.com/bitwisecook/terraform-provider-bigipcontrol/internal/schema"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type objectConfig struct {
	fields  map[string]native.Value
	managed []string
	parts   map[string]map[string]partConfig
}

type partConfig struct {
	kind    string
	fields  map[string]native.Value
	managed []string
}

func objectEdits(spec catalogue.Resource, configured, planned, previous map[string]attr.Value) (objectConfig, error) {
	shape := spec.Schema()
	fields, managed, err := editFields(spec.Fields, shape.Attributes, configured, planned)
	config := objectConfig{fields: fields, managed: managed, parts: make(map[string]map[string]partConfig)}
	if err != nil {
		return config, err
	}
	for _, name := range slices.Sorted(maps.Keys(shape.Blocks)) {
		block, ok := shape.Blocks[name].(schema.SetNestedBlock)
		if !ok || len(block.NestedObject.Blocks) != 0 {
			return config, fmt.Errorf("the writable collection %s must have keyed entries", name)
		}
		field := spec.Fields[name]
		wanted, err := collection(planned[name])
		if err != nil {
			return config, fmt.Errorf("%s: %w", name, err)
		}
		configuredParts, err := collection(configured[name])
		if err != nil {
			return config, fmt.Errorf("%s: %w", name, err)
		}
		priorParts, err := collection(previous[name])
		if err != nil {
			return config, fmt.Errorf("%s: %w", name, err)
		}
		if len(wanted) == 0 && len(priorParts) == 0 {
			continue
		}
		config.parts[field.ID] = make(map[string]partConfig)
		for _, part := range slices.Sorted(maps.Keys(wanted)) {
			fields, managed, err := editFields(field.Parts, block.NestedObject.Attributes,
				configuredParts[part], wanted[part])
			if err != nil {
				return config, fmt.Errorf("%s %s: %w", name, part, err)
			}
			config.parts[field.ID][part] = partConfig{kind: field.Kind, fields: fields, managed: managed}
		}
		for part := range priorParts {
			if _, keeps := wanted[part]; !keeps {
				config.parts[field.ID][part] = partConfig{kind: field.Kind}
			}
		}
	}
	return config, nil
}

// Only explicitly configured fields are managed. An omitted field is
// left to the device, including fields populated by refresh or import.
func editFields(fields map[string]catalogue.Field, attributes map[string]schema.Attribute,
	configured, planned map[string]attr.Value) (map[string]native.Value, []string, error) {
	desired := make(map[string]native.Value)
	var managed []string
	for _, name := range slices.Sorted(maps.Keys(attributes)) {
		field, ok := fields[name]
		definition := attributes[name]
		if !ok || !(definition.IsRequired() || definition.IsOptional()) {
			continue
		}
		value := planned[name]
		if !hasValue(configured[name]) {
			continue
		}
		if value == nil || value.IsUnknown() {
			return nil, nil, fmt.Errorf("%s must be known during planning", name)
		}
		managed = append(managed, field.ID)
		if value.IsNull() {
			continue
		}
		nativeValue, err := toNative(value, field.Form)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
		desired[field.ID] = nativeValue
	}
	return desired, managed, nil
}

func hasValue(value attr.Value) bool { return value != nil && !value.IsNull() }

func toNative(value attr.Value, form string) (native.Value, error) {
	switch value := value.(type) {
	case types.String:
		switch form {
		case "address":
			return native.Address(value.ValueString()), nil
		case "endpoint":
			return native.Endpoint(value.ValueString()), nil
		default:
			return native.Text(value.ValueString()), nil
		}
	case types.Int64:
		return native.Integer(value.ValueInt64()), nil
	case types.Bool:
		return native.Flag(value.ValueBool()), nil
	case types.List:
		var list []native.Value
		for _, item := range value.Elements() {
			text, ok := item.(types.String)
			if !ok || text.IsNull() || text.IsUnknown() {
				return native.Value{}, fmt.Errorf("links must be known string values")
			}
			list = append(list, native.Text(text.ValueString()))
		}
		return native.List(list...), nil
	default:
		return native.Value{}, fmt.Errorf("unsupported field value %T", value)
	}
}

func collection(value attr.Value) (map[string]map[string]attr.Value, error) {
	items := make(map[string]map[string]attr.Value)
	if !hasValue(value) {
		return items, nil
	}
	set, ok := value.(types.Set)
	if !ok || set.IsUnknown() {
		return nil, fmt.Errorf("collection entries must be known during planning")
	}
	for _, raw := range set.Elements() {
		item, ok := raw.(types.Object)
		if !ok || item.IsNull() || item.IsUnknown() {
			return nil, fmt.Errorf("collection entries must be named objects")
		}
		fields := item.Attributes()
		name, ok := fields["name"].(types.String)
		if !ok || name.IsUnknown() || name.ValueString() == "" {
			return nil, fmt.Errorf("collection entries need a known name")
		}
		if _, exists := items[name.ValueString()]; exists {
			return nil, fmt.Errorf("duplicate entry %s", name.ValueString())
		}
		items[name.ValueString()] = fields
	}
	return items, nil
}

func (config objectConfig) draft(tx *native.Transaction, key native.Key, observed *native.Observation) error {
	if observed == nil {
		if err := tx.Add(key, config.fields); err != nil {
			return err
		}
	} else if err := tx.Converge(key, config.fields, config.managed); err != nil {
		return err
	}
	for _, field := range slices.Sorted(maps.Keys(config.parts)) {
		entries := config.parts[field]
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			part := entries[name]
			var existing *native.Observation
			if observed != nil {
				for _, item := range observed.Parts() {
					if item.Name == name && (part.kind == "" || item.Observation.Key().Kind == part.kind) {
						existing = item.Observation
						break
					}
				}
			}
			if part.fields == nil {
				if existing != nil {
					return fmt.Errorf("removing %s entry %s is not supported by the object codec", field, name)
				}
				continue
			}
			if existing == nil {
				return fmt.Errorf("creating %s entry %s is not supported by the object codec", field, name)
			}
			for _, id := range part.managed {
				value, set := part.fields[id]
				at := []string{field, name, id}
				if set {
					if err := tx.Set(key, at, value); err != nil {
						return err
					}
				} else if err := tx.Clear(key, at); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
