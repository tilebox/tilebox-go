package field

import (
	"fmt"
	"slices"

	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// String creates a UTF-8 string field descriptor.
func String(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type: descriptorpb.FieldDescriptorProto_TYPE_STRING,
		},
	}
}

// Bytes creates a raw byte-slice field descriptor.
func Bytes(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type: descriptorpb.FieldDescriptorProto_TYPE_BYTES,
		},
	}
}

// Bool creates a boolean field descriptor.
func Bool(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type: descriptorpb.FieldDescriptorProto_TYPE_BOOL,
		},
	}
}

// Int32 creates a 32-bit signed integer field descriptor.
func Int32(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type: descriptorpb.FieldDescriptorProto_TYPE_INT32,
		},
	}
}

// Int64 creates a 64-bit signed integer field descriptor.
func Int64(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type: descriptorpb.FieldDescriptorProto_TYPE_INT64,
		},
	}
}

// Uint64 creates a 64-bit unsigned integer field descriptor.
func Uint64(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type: descriptorpb.FieldDescriptorProto_TYPE_UINT64,
		},
	}
}

// Float64 creates a 64-bit floating-point (protobuf double) field descriptor.
func Float64(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type: descriptorpb.FieldDescriptorProto_TYPE_DOUBLE,
		},
	}
}

// Duration creates a google.protobuf.Duration field descriptor.
func Duration(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE,
			TypeName: protoTypeName(&durationpb.Duration{}),
		},
	}
}

// Timestamp creates a google.protobuf.Timestamp field descriptor.
func Timestamp(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE,
			TypeName: protoTypeName(&timestamppb.Timestamp{}),
		},
	}
}

// UUID creates a datasets.v1.UUID field descriptor.
func UUID(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE,
			TypeName: protoTypeName(&datasetsv1.UUID{}),
		},
	}
}

// Geometry creates a datasets.v1.Geometry field descriptor.
func Geometry(name string) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE,
			TypeName: protoTypeName(&datasetsv1.Geometry{}),
		},
	}
}

// Message creates a field descriptor using the protobuf type of message.
// The server accepts only supported well-known message types.
func Message(name string, message proto.Message) *Descriptor {
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE,
			TypeName: protoTypeName(message),
		},
	}
}

// ProtoEnum creates a field descriptor using the protobuf type of enum.
// The server accepts only supported well-known enum types.
func ProtoEnum(name string, enum protoreflect.Enum) *Descriptor {
	typeName := fmt.Sprintf(".%s", enum.Type().Descriptor().FullName())
	return &Descriptor{
		name: name,
		info: &typeInfo{
			Type:     descriptorpb.FieldDescriptorProto_TYPE_ENUM,
			TypeName: &typeName,
		},
	}
}

// Enum creates a custom enum field descriptor with the given public string values.
// Supply 1 to 100 nonempty, unique values; the server assigns protobuf names and numbers.
// Non-empty datasets permit only append-only vocabulary updates, while empty datasets may replace or reorder values.
// Repeated custom enums can be marked Queryable and filtered with ContainsAll or ContainsAny.
func Enum(name string, values ...string) *Descriptor {
	return &Descriptor{
		name:       name,
		info:       &typeInfo{Type: descriptorpb.FieldDescriptorProto_TYPE_ENUM},
		enumValues: slices.Clone(values),
	}
}

// protoTypeName returns the fully qualified protobuf type name with a leading dot
func protoTypeName(message proto.Message) *string {
	return new(fmt.Sprintf(".%s", message.ProtoReflect().Descriptor().FullName()))
}

type typeInfo struct {
	Type     descriptorpb.FieldDescriptorProto_Type
	TypeName *string // should be nil for scalar types
}

// FieldRole describes a semantic display role fulfilled by a dataset field.
type FieldRole = datasetsv1.FieldRole

const (
	// RolePrimaryTitle marks the field as the primary human-readable title of a datapoint.
	RolePrimaryTitle FieldRole = datasetsv1.FieldRole_FIELD_ROLE_PRIMARY_TITLE
)

// Descriptor builds a dataset field's protobuf type and annotations.
type Descriptor struct {
	name              string
	info              *typeInfo
	description       string
	exampleValue      string
	sourceJSONPointer *string
	queryable         bool
	jsonSchemaRef     *string
	roles             []FieldRole
	repeated          bool
	enumValues        []string
}

// Description sets the human-readable documentation shown for this field in the dataset schema.
func (d *Descriptor) Description(description string) *Descriptor {
	d.description = description
	return d
}

// ExampleValue sets a sample value shown for this field in the dataset schema.
func (d *Descriptor) ExampleValue(exampleValue string) *Descriptor {
	d.exampleValue = exampleValue
	return d
}

// SourceJSONPointer sets the RFC 6901 JSON Pointer locating this field in the source document. Optional.
func (d *Descriptor) SourceJSONPointer(sourceJSONPointer string) *Descriptor {
	d.sourceJSONPointer = &sourceJSONPointer
	return d
}

// Queryable marks the field for projection into query storage and server-side filtering.
// Only optional fields created with String, Bool, Int32, Int64, Uint64, Float64, Enum, or ProtoEnum can be queryable.
// Enum fields do not count toward the queryable string field limit.
// Repeated fields created with Enum are also supported; other repeated fields are not.
func (d *Descriptor) Queryable() *Descriptor {
	d.queryable = true
	return d
}

// JSONSchemaRef sets the JSON Schema reference advertised for this field. Optional.
func (d *Descriptor) JSONSchemaRef(jsonSchemaRef string) *Descriptor {
	d.jsonSchemaRef = &jsonSchemaRef
	return d
}

// Roles assigns semantic display roles (such as RolePrimaryTitle) to this field, replacing any previously set roles.
func (d *Descriptor) Roles(roles ...FieldRole) *Descriptor {
	d.roles = slices.Clone(roles)
	return d
}

// Repeated marks this field as a repeated (array) protobuf field instead of an optional scalar.
func (d *Descriptor) Repeated() *Descriptor {
	d.repeated = true
	return d
}

// Descriptor implements the datasets.Field interface by returning itself.
func (d *Descriptor) Descriptor() *Descriptor {
	return d
}

func (d *Descriptor) ToProto() *datasetsv1.Field {
	label := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
	if d.repeated {
		label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED
	}

	enumValues := make([]*datasetsv1.EnumValue, len(d.enumValues))
	for i, value := range d.enumValues {
		enumValues[i] = datasetsv1.EnumValue_builder{Value: value}.Build()
	}

	return datasetsv1.Field_builder{
		Descriptor: &descriptorpb.FieldDescriptorProto{
			Name:     &d.name,
			Type:     &d.info.Type,
			TypeName: d.info.TypeName,
			Label:    &label,
		},
		Annotation: datasetsv1.FieldAnnotation_builder{
			Description:       d.description,
			ExampleValue:      d.exampleValue,
			SourceJsonPointer: d.sourceJSONPointer,
			Queryable:         d.queryable,
			JsonSchemaRef:     d.jsonSchemaRef,
			Roles:             d.roles,
			EnumValues:        enumValues,
		}.Build(),
	}.Build()
}
