package cache

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"google.golang.org/protobuf/proto"
)

var (
	rawBytesPrefix   = []byte("\x01B")
	jsonPrefix       = []byte("\x01J")
	protoMessageType = reflect.TypeFor[proto.Message]()
	defaultCodec     = &defaultCacheCodec{}
)

// Codec serializes and deserializes cache entry values.
// Implementations must be safe for concurrent use by multiple goroutines.
type Codec interface {
	// Marshal encodes v into bytes to store in the cache.
	Marshal(v any) ([]byte, error)
	// Unmarshal decodes data into dst, which must be a non-nil pointer.
	Unmarshal(data []byte, dst any) error
}

// DefaultCodec returns the default versioned cache codec.
// It stores []byte values as raw bytes and encodes all other values as UTF-8 JSON
// (with top-level proto.Message values encoded as base64-wrapped protobuf wire bytes),
// matching tilebox-python's default "msgspec" cache wire format for cross-language interoperability.
func DefaultCodec() Codec {
	return defaultCodec
}

type defaultCacheCodec struct{}

func (c *defaultCacheCodec) Marshal(v any) ([]byte, error) {
	if raw, ok := v.([]byte); ok {
		return prependPrefix(rawBytesPrefix, raw), nil
	}

	if msg, ok := v.(proto.Message); ok {
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			return prependPrefix(jsonPrefix, []byte("null")), nil
		}
		wire, err := proto.Marshal(msg)
		if err != nil {
			return nil, fmt.Errorf("marshal protobuf cache entry: %w", err)
		}
		encoded, err := json.Marshal(base64.StdEncoding.EncodeToString(wire))
		if err != nil {
			return nil, fmt.Errorf("encode protobuf cache entry: %w", err)
		}
		return prependPrefix(jsonPrefix, encoded), nil
	}

	if rv := reflect.ValueOf(v); rv.IsValid() && rv.Kind() != reflect.Pointer && reflect.PointerTo(rv.Type()).Implements(protoMessageType) {
		return nil, fmt.Errorf("protobuf cache entry of type %T must be passed as a pointer", v)
	}

	encoded, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshal json cache entry: %w", err)
	}
	return prependPrefix(jsonPrefix, encoded), nil
}

func (c *defaultCacheCodec) Unmarshal(data []byte, dst any) error {
	rv := reflect.ValueOf(dst)
	if !rv.IsValid() || rv.Kind() != reflect.Pointer || rv.IsNil() {
		return errors.New("cache decode destination must be a non-nil pointer")
	}

	if len(data) < 2 {
		return errors.New("invalid cache entry format for default codec: entry is truncated")
	}

	switch {
	case bytes.HasPrefix(data, rawBytesPrefix):
		payload := data[len(rawBytesPrefix):]
		switch out := dst.(type) {
		case *[]byte:
			*out = bytes.Clone(payload)
			return nil
		case *any:
			*out = bytes.Clone(payload)
			return nil
		default:
			return fmt.Errorf("cannot decode raw-bytes cache entry into %T", dst)
		}

	case bytes.HasPrefix(data, jsonPrefix):
		payload := data[len(jsonPrefix):]
		if msg, ok := dst.(proto.Message); ok {
			return unmarshalBase64Proto(payload, msg)
		}
		if elem := rv.Elem(); elem.Kind() == reflect.Pointer && elem.Type().Implements(protoMessageType) {
			if bytes.Equal(bytes.TrimSpace(payload), []byte("null")) {
				elem.SetZero()
				return nil
			}
			msgVal := reflect.New(elem.Type().Elem())
			if err := unmarshalBase64Proto(payload, msgVal.Interface().(proto.Message)); err != nil {
				return err
			}
			elem.Set(msgVal)
			return nil
		}
		if err := json.Unmarshal(payload, dst); err != nil {
			return fmt.Errorf("unmarshal json cache entry: %w", err)
		}
		return nil

	default:
		return errors.New("invalid cache entry format for default codec: if this entry was written with another codec, configure the same codec on this runner")
	}
}

func prependPrefix(prefix, payload []byte) []byte {
	out := make([]byte, len(prefix)+len(payload))
	copy(out, prefix)
	copy(out[len(prefix):], payload)
	return out
}

func unmarshalBase64Proto(payload []byte, dst proto.Message) error {
	var b64 *string
	if err := json.Unmarshal(payload, &b64); err != nil {
		return fmt.Errorf("decode protobuf cache entry: %w", err)
	}
	if b64 == nil {
		return errors.New("cannot decode null cache entry into non-pointer protobuf destination")
	}
	wire, err := base64.StdEncoding.DecodeString(*b64)
	if err != nil {
		return fmt.Errorf("decode protobuf base64 cache entry: %w", err)
	}
	if err := proto.Unmarshal(wire, dst); err != nil {
		return fmt.Errorf("unmarshal protobuf cache entry: %w", err)
	}
	return nil
}
