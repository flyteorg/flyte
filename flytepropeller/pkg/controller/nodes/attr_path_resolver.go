package nodes

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/shamaton/msgpack/v2"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/flyteorg/flyte/flyteidl/clients/go/coreutils"
	"github.com/flyteorg/flyte/flyteidl/gen/pb-go/flyteidl/core"
	"github.com/flyteorg/flyte/flytepropeller/pkg/controller/nodes/common"
	"github.com/flyteorg/flyte/flytepropeller/pkg/controller/nodes/errors"
	"github.com/flyteorg/flyte/flytestdlib/storage"
)

// resolveAttrPathInPromise resolves the literal with attribute path
// If the promise is chained with attributes (e.g. promise.a["b"][0]), then we need to resolve the promise
func resolveAttrPathInPromise(ctx context.Context, datastore *storage.DataStore, nodeID string, literal *core.Literal, bindAttrPath []*core.PromiseAttribute) (*core.Literal, error) {
	var currVal *core.Literal = literal
	var tmpVal *core.Literal
	var err error
	var exist bool
	index := 0

	for _, attr := range bindAttrPath {
		if currVal.GetOffloadedMetadata() != nil {
			// currVal will be overwritten with the contents of the offloaded data which contains the actual large literal.
			err := common.ReadLargeLiteral(ctx, datastore, currVal)
			if err != nil {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID, "failed to read offloaded metadata for promise")
			}
		}
		switch currVal.GetValue().(type) {
		case *core.Literal_OffloadedMetadata:
			return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID, "unexpected offloaded metadata type")
		case *core.Literal_Map:
			tmpVal, exist = currVal.GetMap().GetLiterals()[attr.GetStringValue()]
			if !exist {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID, "key [%v] does not exist in literal %v", attr.GetStringValue(), currVal.GetMap().GetLiterals())
			}
			currVal = tmpVal
			index++
		case *core.Literal_Collection:
			if int(attr.GetIntValue()) >= len(currVal.GetCollection().GetLiterals()) {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID, "index [%v] is out of range of %v", attr.GetIntValue(), currVal.GetCollection().GetLiterals())
			}
			currVal = currVal.GetCollection().GetLiterals()[attr.GetIntValue()]
			index++
		default:
			break
		}
	}

	// resolve dataclass and Pydantic BaseModel
	if scalar := currVal.GetScalar(); scalar != nil {
		if binary := scalar.GetBinary(); binary != nil {
			currVal, err = resolveAttrPathInBinary(nodeID, binary, bindAttrPath[index:])
			if err != nil {
				return nil, err
			}
		} else if generic := scalar.GetGeneric(); generic != nil {
			currVal, err = resolveAttrPathInPbStruct(nodeID, generic, bindAttrPath[index:])
			if err != nil {
				return nil, err
			}
		}
	}

	return currVal, nil
}

// resolveAttrPathInPbStruct resolves the protobuf struct (e.g. dataclass) with attribute path
func resolveAttrPathInPbStruct(nodeID string, st *structpb.Struct, bindAttrPath []*core.PromiseAttribute) (*core.Literal, error) {

	var currVal any
	var tmpVal any
	var exist bool

	currVal = st.AsMap()

	// Turn the current value to a map so it can be resolved more easily
	for _, attr := range bindAttrPath {
		switch resolvedVal := currVal.(type) {
		// map
		case map[string]any:
			tmpVal, exist = resolvedVal[attr.GetStringValue()]
			if !exist {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID, "key [%v] does not exist in literal %v", attr.GetStringValue(), currVal)
			}
			currVal = tmpVal
		// list
		case []any:
			index := int(attr.GetIntValue())
			if index < 0 || index >= len(resolvedVal) {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID,
					"index [%v] is out of range of %v", index, resolvedVal)
			}
			currVal = resolvedVal[attr.GetIntValue()]
		}
	}

	// After resolve, convert the interface to literal
	literal, err := convertInterfaceToLiteral(nodeID, currVal)

	return literal, err
}

// resolveAttrPathInBinary resolves the binary idl object (e.g. dataclass, pydantic basemodel) with attribute path
func resolveAttrPathInBinary(nodeID string, binaryIDL *core.Binary, bindAttrPath []*core.PromiseAttribute) (*core.Literal, error) {

	binaryBytes := binaryIDL.GetValue()
	serializationFormat := binaryIDL.GetTag()

	if serializationFormat != coreutils.MESSAGEPACK {
		return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID,
			"Unsupported format '%v' found for literal value.\n"+
				"Please ensure the serialization format is supported.", serializationFormat)
	}

	// Walk the encoded bytes and keep the resolved value's original encoding. Decoding to Go maps and
	// re-encoding would emit map keys in Go's random iteration order, so the same input would produce
	// different bytes (and cache keys) on every execution.
	currBytes := binaryBytes
	for _, attr := range bindAttrPath {
		kind, count, headerLen, err := readMsgpackHeader(currBytes, 0)
		if err != nil {
			return nil, err
		}
		switch kind {
		case msgpackMap:
			// TODO: for cases like Dict[int, Any] in a dataclass, this will fail,
			// will support it in the future when flytekit supports it
			promise, ok := attr.GetValue().(*core.PromiseAttribute_StringValue)
			if !ok {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID,
					"unexpected attribute type [%T] for value %v", attr.GetValue(), attr.GetValue())
			}
			var found []byte
			offset := headerLen
			for i := 0; i < count; i++ {
				keyEnd, err := msgpackValueEnd(currBytes, offset)
				if err != nil {
					return nil, err
				}
				valueEnd, err := msgpackValueEnd(currBytes, keyEnd)
				if err != nil {
					return nil, err
				}
				var key any
				if err := msgpack.Unmarshal(currBytes[offset:keyEnd], &key); err != nil {
					return nil, err
				}
				// Keep the last match, as decoding into a Go map would.
				if key == promise.StringValue {
					found = currBytes[keyEnd:valueEnd]
				}
				offset = valueEnd
			}
			if found == nil {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID, "key [%v] does not exist in literal %v", attr.GetStringValue(), decodeMsgpackForError(currBytes))
			}
			currBytes = found
		case msgpackArray:
			promise, ok := attr.GetValue().(*core.PromiseAttribute_IntValue)
			if !ok {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID,
					"unexpected attribute type [%T] for value %v", attr.GetValue(), attr.GetValue())
			}
			index := int(promise.IntValue) // convert to int64
			if index < 0 || index >= count {
				return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID,
					"index [%v] is out of range of %v", index, decodeMsgpackForError(currBytes))
			}
			elements, err := msgpackArrayElements(currBytes)
			if err != nil {
				return nil, err
			}
			currBytes = elements[index]
		default:
			currVal := decodeMsgpackForError(currBytes)
			return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID, "unexpected type [%T] for value %v", currVal, currVal)
		}
	}

	var currVal any
	if err := msgpack.Unmarshal(currBytes, &currVal); err != nil {
		return nil, err
	}

	// In arrayNodeHandler, the resolved value should be a literal collection.
	// If the current value is already a collection, convert it to a literal collection.
	// This conversion does not affect how Flytekit processes the resolved value.
	if _, ok := currVal.([]any); ok {
		elements, err := msgpackArrayElements(currBytes)
		if err != nil {
			return nil, err
		}
		literals := make([]*core.Literal, len(elements))
		for i, element := range elements {
			literals[i] = constructResolvedBinary(bytes.Clone(element), serializationFormat)
		}

		return &core.Literal{
			Value: &core.Literal_Collection{
				Collection: &core.LiteralCollection{
					Literals: literals,
				},
			},
		}, nil
	}

	// Check if the current value is a primitive type, and if it is convert that to a literal scalar
	if isPrimitiveType(currVal) {
		primitiveLiteral, err := convertInterfaceToLiteralScalar(nodeID, currVal)
		if err != nil {
			return nil, err
		}
		if primitiveLiteral != nil {
			return &core.Literal{
				Value: primitiveLiteral,
			}, nil
		}
	}

	// Construct and return the binary-encoded literal
	return constructResolvedBinary(bytes.Clone(currBytes), serializationFormat), nil
}

type msgpackKind int

const (
	msgpackScalar msgpackKind = iota
	msgpackMap
	msgpackArray
)

// readMsgpackHeader reads the header of the MessagePack value at b[offset]. For maps and arrays, count is the
// number of key/value pairs or elements that follow the header; for other values it is the payload length.
func readMsgpackHeader(b []byte, offset int) (kind msgpackKind, count int, headerLen int, err error) {
	if offset >= len(b) {
		return 0, 0, 0, fmt.Errorf("unexpected end of msgpack data at offset %d", offset)
	}
	readLen := func(size int) (int, error) {
		if offset+1+size > len(b) {
			return 0, fmt.Errorf("unexpected end of msgpack data at offset %d", offset)
		}
		switch size {
		case 1:
			return int(b[offset+1]), nil
		case 2:
			return int(binary.BigEndian.Uint16(b[offset+1:])), nil
		default:
			return int(binary.BigEndian.Uint32(b[offset+1:])), nil
		}
	}

	c := b[offset]
	switch {
	case c <= 0x7f, c >= 0xe0, c == 0xc0, c == 0xc2, c == 0xc3: // fixint, nil, bool
		return msgpackScalar, 0, 1, nil
	case c <= 0x8f: // fixmap
		return msgpackMap, int(c & 0x0f), 1, nil
	case c <= 0x9f: // fixarray
		return msgpackArray, int(c & 0x0f), 1, nil
	case c <= 0xbf: // fixstr
		return msgpackScalar, int(c & 0x1f), 1, nil
	}

	switch c {
	case 0xc4, 0xd9: // bin 8, str 8
		count, err = readLen(1)
		return msgpackScalar, count, 2, err
	case 0xc5, 0xda: // bin 16, str 16
		count, err = readLen(2)
		return msgpackScalar, count, 3, err
	case 0xc6, 0xdb: // bin 32, str 32
		count, err = readLen(4)
		return msgpackScalar, count, 5, err
	case 0xc7: // ext 8: length, type, data
		count, err = readLen(1)
		return msgpackScalar, count, 3, err
	case 0xc8: // ext 16
		count, err = readLen(2)
		return msgpackScalar, count, 4, err
	case 0xc9: // ext 32
		count, err = readLen(4)
		return msgpackScalar, count, 6, err
	case 0xcc, 0xd0: // uint 8, int 8
		return msgpackScalar, 1, 1, nil
	case 0xcd, 0xd1: // uint 16, int 16
		return msgpackScalar, 2, 1, nil
	case 0xca, 0xce, 0xd2: // float 32, uint 32, int 32
		return msgpackScalar, 4, 1, nil
	case 0xcb, 0xcf, 0xd3: // float 64, uint 64, int 64
		return msgpackScalar, 8, 1, nil
	case 0xd4, 0xd5, 0xd6, 0xd7, 0xd8: // fixext 1, 2, 4, 8, 16: type, data
		return msgpackScalar, 1 << (c - 0xd4), 2, nil
	case 0xdc: // array 16
		count, err = readLen(2)
		return msgpackArray, count, 3, err
	case 0xdd: // array 32
		count, err = readLen(4)
		return msgpackArray, count, 5, err
	case 0xde: // map 16
		count, err = readLen(2)
		return msgpackMap, count, 3, err
	case 0xdf: // map 32
		count, err = readLen(4)
		return msgpackMap, count, 5, err
	}
	return 0, 0, 0, fmt.Errorf("invalid msgpack format byte 0x%x at offset %d", c, offset)
}

// msgpackValueEnd returns the offset just past the MessagePack value that starts at b[offset].
func msgpackValueEnd(b []byte, offset int) (int, error) {
	kind, count, headerLen, err := readMsgpackHeader(b, offset)
	if err != nil {
		return 0, err
	}
	end := offset + headerLen
	switch kind {
	case msgpackMap:
		count *= 2
		fallthrough
	case msgpackArray:
		for i := 0; i < count; i++ {
			if end, err = msgpackValueEnd(b, end); err != nil {
				return 0, err
			}
		}
	default:
		end += count
	}
	if end > len(b) {
		return 0, fmt.Errorf("unexpected end of msgpack data at offset %d", offset)
	}
	return end, nil
}

// msgpackArrayElements returns the encoded elements of the MessagePack array in b.
func msgpackArrayElements(b []byte) ([][]byte, error) {
	kind, count, headerLen, err := readMsgpackHeader(b, 0)
	if err != nil {
		return nil, err
	}
	if kind != msgpackArray {
		return nil, fmt.Errorf("msgpack value is not an array")
	}
	elements := make([][]byte, 0, count)
	start := headerLen
	for i := 0; i < count; i++ {
		end, err := msgpackValueEnd(b, start)
		if err != nil {
			return nil, err
		}
		elements = append(elements, b[start:end])
		start = end
	}
	return elements, nil
}

// decodeMsgpackForError decodes b so that it can be shown in an error message.
func decodeMsgpackForError(b []byte) any {
	var v any
	if err := msgpack.Unmarshal(b, &v); err != nil {
		return b
	}
	return v
}

// isPrimitiveType checks if the value is a primitive type
func isPrimitiveType(value any) bool {
	switch value.(type) {
	case string, uint8, uint16, uint32, uint64, uint, int8, int16, int32, int64, int, float32, float64, bool:
		return true
	}
	return false
}

func constructResolvedBinary(resolvedBinaryBytes []byte, serializationFormat string) *core.Literal {
	return &core.Literal{
		Value: &core.Literal_Scalar{
			Scalar: &core.Scalar{
				Value: &core.Scalar_Binary{
					Binary: &core.Binary{
						Value: resolvedBinaryBytes,
						Tag:   serializationFormat,
					},
				},
			},
		},
	}
}

// convertInterfaceToLiteral converts the protobuf struct (e.g. dataclass) to literal
func convertInterfaceToLiteral(nodeID string, obj interface{}) (*core.Literal, error) {

	literal := &core.Literal{}

	switch obj := obj.(type) {
	case map[string]interface{}:
		newSt, err := structpb.NewStruct(obj)
		if err != nil {
			return nil, err
		}
		literal.Value = &core.Literal_Scalar{
			Scalar: &core.Scalar{
				Value: &core.Scalar_Generic{
					Generic: newSt,
				},
			},
		}
	case []interface{}:
		literals := []*core.Literal{}
		for _, v := range obj {
			// recursively convert the interface to literal
			literal, err := convertInterfaceToLiteral(nodeID, v)
			if err != nil {
				return nil, err
			}
			literals = append(literals, literal)
		}
		literal.Value = &core.Literal_Collection{
			Collection: &core.LiteralCollection{
				Literals: literals,
			},
		}
	case interface{}:
		scalar, err := convertInterfaceToLiteralScalarWithNodeID(nodeID, obj)
		if err != nil {
			return nil, err
		}
		literal.Value = scalar
	}

	return literal, nil
}

// convertInterfaceToLiteralScalar converts a single value to a literal scalar
func convertInterfaceToLiteralScalar(nodeID string, obj interface{}) (*core.Literal_Scalar, error) {
	value := &core.Primitive{}

	switch obj := obj.(type) {
	case string:
		value.Value = &core.Primitive_StringValue{StringValue: obj}
	case uint8:
		value.Value = &core.Primitive_Integer{Integer: int64(obj)}
	case uint16:
		value.Value = &core.Primitive_Integer{Integer: int64(obj)}
	case uint32:
		value.Value = &core.Primitive_Integer{Integer: int64(obj)}
	case uint64:
		if obj > math.MaxInt64 {
			return nil, errors.Errorf(errors.InvalidPrimitiveType, nodeID, "uint64 value is too large to be converted to int64")
		}
		value.Value = &core.Primitive_Integer{Integer: int64(obj)} // #nosec G115
	case uint:
		if obj > math.MaxInt64 {
			return nil, errors.Errorf(errors.InvalidPrimitiveType, nodeID, "uint value is too large to be converted to int64")
		}
		value.Value = &core.Primitive_Integer{Integer: int64(obj)} // #nosec G115
	case int8:
		value.Value = &core.Primitive_Integer{Integer: int64(obj)}
	case int16:
		value.Value = &core.Primitive_Integer{Integer: int64(obj)}
	case int32:
		value.Value = &core.Primitive_Integer{Integer: int64(obj)}
	case int64:
		value.Value = &core.Primitive_Integer{Integer: obj}
	case int:
		value.Value = &core.Primitive_Integer{Integer: int64(obj)}
	case float32:
		value.Value = &core.Primitive_FloatValue{FloatValue: float64(obj)}
	case float64:
		value.Value = &core.Primitive_FloatValue{FloatValue: obj}
	case bool:
		value.Value = &core.Primitive_Boolean{Boolean: obj}
	default:
		return nil, errors.Errorf(errors.InvalidPrimitiveType, nodeID, "Failed to resolve interface to literal scalar")
	}

	return &core.Literal_Scalar{
		Scalar: &core.Scalar{
			Value: &core.Scalar_Primitive{
				Primitive: value,
			},
		},
	}, nil
}

func convertInterfaceToLiteralScalarWithNodeID(nodeID string, obj interface{}) (*core.Literal_Scalar, error) {
	literal, err := convertInterfaceToLiteralScalar(nodeID, obj)
	if err != nil {
		return nil, errors.Errorf(errors.PromiseAttributeResolveError, nodeID, "Failed to resolve interface to literal scalar")
	}
	return literal, nil
}
