// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	catalogue "github.com/bitwisecook/terraform-provider-bigip-control/internal/schema"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type objectConfig struct {
	fields  map[string]native.Value
	managed []string
	parts   map[string]map[string]partConfig
	// deferred lists the configured paths whose values another resource
	// supplies during apply.
	deferred []string
	// opaque reports a deferred collection, whose entries cannot be drafted.
	opaque bool
}

// knownAfterApply is the source that a preview shows for a deferred value.
const knownAfterApply = "known after apply"

type partConfig struct {
	kind    string
	fields  map[string]native.Value
	managed []string
}

// objectEdits compiles the configuration into edits. The released attributes
// were configured by the last apply and are now absent, so they go back to
// their defaults.
func objectEdits(spec catalogue.Resource, configured, planned, previous map[string]attr.Value,
	released []string) (objectConfig, error) {
	shape := spec.Schema()
	fields, managed, deferred, err := editFields(spec.Fields, shape.Attributes, configured, planned)
	config := objectConfig{fields: fields, managed: managed, deferred: deferred,
		parts: make(map[string]map[string]partConfig)}
	if err != nil {
		return config, err
	}
	for _, name := range released {
		config.managed = append(config.managed, spec.Fields[name].ID)
	}
	for _, name := range slices.Sorted(maps.Keys(shape.Blocks)) {
		block, ok := shape.Blocks[name].(schema.SetNestedBlock)
		if !ok || len(block.NestedObject.Blocks) != 0 {
			return config, fmt.Errorf("the writable collection %s must have keyed entries", name)
		}
		field := spec.Fields[name]
		if deferredEntries(configured[name]) || deferredEntries(planned[name]) {
			config.deferred = append(config.deferred, name)
			config.opaque = true
			continue
		}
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
			if err := checkEntryName(field.Kind, part); err != nil {
				return config, fmt.Errorf("%s: %w", name, err)
			}
			fields, managed, deferred, err := editFields(field.Parts, block.NestedObject.Attributes,
				configuredParts[part], wanted[part])
			if err != nil {
				return config, fmt.Errorf("%s %s: %w", name, part, err)
			}
			for _, attribute := range deferred {
				config.deferred = append(config.deferred, fmt.Sprintf("%s[%s].%s", name, part, attribute))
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

// urlNames is the form of the name of a URL entry of a WAF policy. The device
// refuses another form only after the library has started to write.
var urlNames = map[string]*regexp.Regexp{
	"asm/policy/url":           regexp.MustCompile(`^https?:.`),
	"asm/policy/websocket-url": regexp.MustCompile(`^wss?:.`),
}

func checkEntryName(kind, name string) error {
	if form := urlNames[kind]; form != nil && !form.MatchString(name) {
		example := "http:/index.html or https:/index.html"
		if kind == "asm/policy/websocket-url" {
			example = "ws:/chat or wss:/chat"
		}
		return fmt.Errorf("the name of the entry %q needs the protocol before the URL, such as %s", name, example)
	}
	return nil
}

// deferredEntries reports a collection whose entries, or the names of its
// entries, are known only during apply.
func deferredEntries(value attr.Value) bool {
	set, ok := value.(types.Set)
	if !ok || set.IsNull() {
		return false
	}
	if set.IsUnknown() {
		return true
	}
	return slices.ContainsFunc(set.Elements(), func(entry attr.Value) bool {
		item, ok := entry.(types.Object)
		if entry.IsUnknown() || !ok {
			return entry.IsUnknown()
		}
		name := item.Attributes()["name"]
		return name != nil && name.IsUnknown()
	})
}

// replaces reports a change that Terraform makes with a replacement. The plugin
// framework tells it to Terraform, but not to ModifyPlan.
func replaces(ctx context.Context, attributes map[string]schema.Attribute, configured, previous, planned map[string]attr.Value) bool {
	for name, attribute := range attributes {
		before, after := previous[name], planned[name]
		if before != nil && after != nil && !before.Equal(after) && hasValue(configured[name]) && replaceOnly(ctx, attribute) {
			return true
		}
	}
	return false
}

// replaceOnly reports an attribute that only a new object can have.
func replaceOnly(ctx context.Context, attribute schema.Attribute) bool {
	var modifiers []planmodifier.Describer
	switch attribute := attribute.(type) {
	case schema.StringAttribute:
		modifiers = describers(attribute.PlanModifiers)
	case schema.BoolAttribute:
		modifiers = describers(attribute.PlanModifiers)
	case schema.Int64Attribute:
		modifiers = describers(attribute.PlanModifiers)
	case schema.ListAttribute:
		modifiers = describers(attribute.PlanModifiers)
	}
	return slices.ContainsFunc(modifiers, func(modifier planmodifier.Describer) bool {
		text := modifier.Description(ctx)
		return text == stringplanmodifier.RequiresReplace().Description(ctx) ||
			text == stringplanmodifier.RequiresReplaceIfConfigured().Description(ctx)
	})
}

func describers[M planmodifier.Describer](modifiers []M) []planmodifier.Describer {
	result := make([]planmodifier.Describer, 0, len(modifiers))
	for _, modifier := range modifiers {
		result = append(result, modifier)
	}
	return result
}

// configuredFields lists the attributes that the configuration gives. They
// are the ones that the resource manages.
func configuredFields(spec catalogue.Resource, configured map[string]attr.Value) []string {
	names := []string{}
	for _, name := range slices.Sorted(maps.Keys(spec.Fields)) {
		if spec.Fields[name].Kind == "" && hasValue(configured[name]) {
			names = append(names, name)
		}
	}
	return names
}

// Only explicitly configured fields are managed. An omitted field is
// left to the device, including fields populated by refresh or import.
func editFields(fields map[string]catalogue.Field, attributes map[string]schema.Attribute,
	configured, planned map[string]attr.Value) (map[string]native.Value, []string, []string, error) {
	desired := make(map[string]native.Value)
	var managed, deferred []string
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
		managed = append(managed, field.ID)
		if value == nil || unresolved(value) {
			desired[field.ID] = native.Pending(knownAfterApply)
			deferred = append(deferred, name)
			continue
		}
		if value.IsNull() {
			continue
		}
		nativeValue, err := toNative(value, field.Form)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", name, err)
		}
		desired[field.ID] = nativeValue
	}
	return desired, managed, deferred, nil
}

// unresolved reports a value that is unknown, in full or in one of its items.
func unresolved(value attr.Value) bool {
	list, ok := value.(types.List)
	return value.IsUnknown() || ok && slices.ContainsFunc(list.Elements(), attr.Value.IsUnknown)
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
		case "integer":
			// The field is a number, or a word such as disabled.
			if number, err := strconv.ParseInt(value.ValueString(), 10, 64); err == nil {
				return native.Integer(number), nil
			}
			return native.Text(value.ValueString()), nil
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
	if observed == nil && len(config.deferred) != 0 {
		// Converge adds an absent object, and accepts a value that comes later.
		if err := tx.Converge(key, config.fields, nil); err != nil {
			return err
		}
	} else if observed == nil {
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
			existing := entryOf(observed, part.kind, name)
			// The entry can be there as a copy, with the name of the copy.
			at := name
			if existing != nil {
				if copied := existing.Key().Name; copied != "" {
					at = copied
				}
			}
			if part.fields == nil {
				if existing != nil {
					if err := tx.Delete(existing.Key()); err != nil {
						return err
					}
				}
				continue
			}
			if existing == nil {
				if err := addEntry(tx, key.Part(part.kind, name), part.fields); err != nil {
					return err
				}
				continue
			}
			for _, id := range part.managed {
				value, set := part.fields[id]
				at := []string{field, at, id}
				if set && value.Kind() == native.PendingValue {
					if err := tx.Pending(key, at, knownAfterApply); err != nil {
						return err
					}
				} else if set {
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

// entryOf finds the entry of a name in an object, or the copy in its place.
func entryOf(observed *native.Observation, kind, name string) *native.Observation {
	if observed == nil {
		return nil
	}
	var names []string
	byName := make(map[string]*native.Observation)
	for _, item := range observed.Parts() {
		if kind == "" || item.Observation.Key().Kind == kind {
			names = append(names, entryName(item))
			byName[entryName(item)] = item.Observation
		}
	}
	if found := byName[name]; found != nil {
		return found
	}
	return byName[copyOf(kind, name, names)]
}

// entryName is the name of an entry in its collection. The SDK can put the
// collection before it in the name of the part.
func entryName(part native.Part) string {
	if name := part.Observation.Key().Name; name != "" {
		return name
	}
	return part.Name
}

// copySuffix is what the library adds to the name of an original for its copy.
var copySuffix = regexp.MustCompile(`^_g[0-9a-fA-F]{12}$`)

// copyOf returns the copy of an Access profile that a virtual server has in place
// of the profile, or "". The configuration still names the original, and only a
// revert of the run that made the copy gives the original its traffic again.
func copyOf(kind, name string, names []string) string {
	if kind != "ltm/virtual/profiles" || slices.Contains(names, name) {
		return ""
	}
	found := ""
	for _, one := range names {
		suffix, ok := strings.CutPrefix(one, name)
		if !ok || !copySuffix.MatchString(suffix) {
			continue
		}
		if found != "" {
			return ""
		}
		found = one
	}
	return found
}

// addEntry adds an absent entry. Converge accepts a value that comes later, and
// Add does not.
func addEntry(tx *native.Transaction, key native.Key, fields map[string]native.Value) error {
	for _, value := range fields {
		if value.Kind() == native.PendingValue {
			return tx.Converge(key, fields, nil)
		}
	}
	return tx.Add(key, fields)
}
