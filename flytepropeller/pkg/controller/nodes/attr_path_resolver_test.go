package nodes

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shamaton/msgpack/v2"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/flyteorg/flyte/flyteidl/clients/go/coreutils"
	"github.com/flyteorg/flyte/flyteidl/gen/pb-go/flyteidl/core"
	"github.com/flyteorg/flyte/flytepropeller/pkg/controller/nodes/errors"
)

// FlyteFile and FlyteDirectory represented as map[any]any
type FlyteFile map[any]any
type FlyteDirectory map[any]any

// InnerDC struct (equivalent to InnerDC dataclass in Python)
type InnerDC struct {
	A int                 `json:"a"`
	B float64             `json:"b"`
	C string              `json:"c"`
	D bool                `json:"d"`
	E []int               `json:"e"`
	F []FlyteFile         `json:"f"`
	G [][]int             `json:"g"`
	H []map[int]bool      `json:"h"`
	I map[int]bool        `json:"i"`
	J map[int]FlyteFile   `json:"j"`
	K map[int][]int       `json:"k"`
	L map[int]map[int]int `json:"l"`
	M map[string]string   `json:"m"`
	N FlyteFile           `json:"n"`
	O FlyteDirectory      `json:"o"`
}

// DC struct (equivalent to DC dataclass in Python)
type DC struct {
	Aint8   int8                `json:"aint8"`
	Aint16  int16               `json:"aint16"`
	Aint32  int32               `json:"aint32"`
	Aint64  int64               `json:"aint64"`
	Aint    int                 `json:"aint"`
	Auint8  uint8               `json:"auint8"`
	Auint16 uint16              `json:"auint16"`
	Auint32 uint32              `json:"auint32"`
	Auint64 uint64              `json:"auint64"`
	Auint   uint                `json:"auint"`
	B       float64             `json:"b"`
	C       string              `json:"c"`
	D       bool                `json:"d"`
	E       []int               `json:"e"`
	F       []FlyteFile         `json:"f"`
	G       [][]int             `json:"g"`
	H       []map[int]bool      `json:"h"`
	I       map[int]bool        `json:"i"`
	J       map[int]FlyteFile   `json:"j"`
	K       map[int][]int       `json:"k"`
	L       map[int]map[int]int `json:"l"`
	M       map[string]string   `json:"m"`
	N       FlyteFile           `json:"n"`
	O       FlyteDirectory      `json:"o"`
	Inner   InnerDC             `json:"inner_dc"`
}

func NewScalarLiteral(value string) *core.Literal {
	return &core.Literal{
		Value: &core.Literal_Scalar{
			Scalar: &core.Scalar{
				Value: &core.Scalar_Primitive{
					Primitive: &core.Primitive{
						Value: &core.Primitive_StringValue{
							StringValue: value,
						},
					},
				},
			},
		},
	}
}

func NewStructFromMap(m map[string]any) *structpb.Struct {
	st, _ := structpb.NewStruct(m)
	return st
}

func TestResolveAttrPathInStruct(t *testing.T) {

	args := []struct {
		literal  *core.Literal
		path     []*core.PromiseAttribute
		expected *core.Literal
		hasError bool
	}{
		// - map {"foo": "bar"}
		{
			literal: &core.Literal{
				Value: &core.Literal_Map{
					Map: &core.LiteralMap{
						Literals: map[string]*core.Literal{
							"foo": NewScalarLiteral("bar"),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
			},
			expected: NewScalarLiteral("bar"),
			hasError: false,
		},
		// - collection ["foo", "bar"]
		{
			literal: &core.Literal{
				Value: &core.Literal_Collection{
					Collection: &core.LiteralCollection{
						Literals: []*core.Literal{
							NewScalarLiteral("foo"),
							NewScalarLiteral("bar"),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 1,
					},
				},
			},
			expected: NewScalarLiteral("bar"),
			hasError: false,
		},
		// - struct1 {"foo": "bar"}
		{
			literal: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Generic{
							Generic: NewStructFromMap(map[string]any{"foo": "bar"}),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
			},
			expected: NewScalarLiteral("bar"),
			hasError: false,
		},
		// - struct2 {"foo": ["bar1", "bar2"]}
		{
			literal: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Generic{
							Generic: NewStructFromMap(
								map[string]any{
									"foo": []any{"bar1", "bar2"},
								},
							),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 1,
					},
				},
			},
			expected: NewScalarLiteral("bar2"),
			hasError: false,
		},
		// - nested list struct {"foo": [["bar1", "bar2"]]}
		{
			literal: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Generic{
							Generic: NewStructFromMap(
								map[string]any{
									"foo": []any{[]any{"bar1", "bar2"}},
								},
							),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Collection{
					Collection: &core.LiteralCollection{
						Literals: []*core.Literal{
							{
								Value: &core.Literal_Collection{
									Collection: &core.LiteralCollection{
										Literals: []*core.Literal{
											NewScalarLiteral("bar1"),
											NewScalarLiteral("bar2"),
										},
									},
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		// - map+collection+struct {"foo": [{"bar": "car"}]}
		{
			literal: &core.Literal{
				Value: &core.Literal_Map{
					Map: &core.LiteralMap{
						Literals: map[string]*core.Literal{
							"foo": {
								Value: &core.Literal_Collection{
									Collection: &core.LiteralCollection{
										Literals: []*core.Literal{
											{
												Value: &core.Literal_Scalar{
													Scalar: &core.Scalar{
														Value: &core.Scalar_Generic{
															Generic: NewStructFromMap(map[string]any{"bar": "car"}),
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 0,
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "bar",
					},
				},
			},
			expected: NewScalarLiteral("car"),
			hasError: false,
		},
		// - nested map {"foo": {"bar": {"baz": 42}}}
		{
			literal: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Generic{
							Generic: NewStructFromMap(
								map[string]any{
									"foo": map[string]any{
										"bar": map[string]any{
											"baz": 42,
										},
									},
								},
							),
						},
					},
				},
			},
			// Test accessing the entire nested map at foo.bar
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "bar",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Generic{
							Generic: NewStructFromMap(
								map[string]any{
									"baz": 42,
								},
							),
						},
					},
				},
			},
			hasError: false,
		},
		// - exception key error with map
		{
			literal: &core.Literal{
				Value: &core.Literal_Map{
					Map: &core.LiteralMap{
						Literals: map[string]*core.Literal{
							"foo": NewScalarLiteral("bar"),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "random",
					},
				},
			},
			expected: &core.Literal{},
			hasError: true,
		},
		// - exception out of range with collection
		{
			literal: &core.Literal{
				Value: &core.Literal_Collection{
					Collection: &core.LiteralCollection{
						Literals: []*core.Literal{
							NewScalarLiteral("foo"),
							NewScalarLiteral("bar"),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 2,
					},
				},
			},
			expected: &core.Literal{},
			hasError: true,
		},
		// - exception key error with struct
		{
			literal: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Generic{
							Generic: NewStructFromMap(map[string]any{"foo": "bar"}),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "random",
					},
				},
			},
			expected: &core.Literal{},
			hasError: true,
		},
		// - exception out of range with struct
		{
			literal: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Generic{
							Generic: NewStructFromMap(
								map[string]any{
									"foo": []any{"bar1", "bar2"},
								},
							),
						},
					},
				},
			},
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 100,
					},
				},
			},
			expected: &core.Literal{},
			hasError: true,
		},
	}

	for i, arg := range args {
		resolved, err := resolveAttrPathInPromise(context.Background(), nil, "", arg.literal, arg.path)
		if arg.hasError {
			assert.Error(t, err, i)
			assert.ErrorContains(t, err, errors.PromiseAttributeResolveError, i)
		} else {
			assert.Equal(t, arg.expected, resolved, i)
		}
	}
}

func createNestedDC() DC {
	flyteFile := FlyteFile{
		"path": "s3://my-s3-bucket/example.txt",
	}

	flyteDirectory := FlyteDirectory{
		"path": "s3://my-s3-bucket/s3_flyte_dir",
	}

	// Example of initializing InnerDC
	innerDC := InnerDC{
		A: -1,
		B: -2.1,
		C: "Hello, Flyte",
		D: false,
		E: []int{0, 1, 2, -1, -2},
		F: []FlyteFile{flyteFile},
		G: [][]int{{0}, {1}, {-1}},
		H: []map[int]bool{{0: false}, {1: true}, {-1: true}},
		I: map[int]bool{0: false, 1: true, -1: false},
		J: map[int]FlyteFile{
			0:  flyteFile,
			1:  flyteFile,
			-1: flyteFile,
		},
		K: map[int][]int{
			0: {0, 1, -1},
		},
		L: map[int]map[int]int{
			1: {-1: 0},
		},
		M: map[string]string{
			"key": "value",
		},
		N: flyteFile,
		O: flyteDirectory,
	}

	// Initializing DC
	dc := DC{
		Aint8:   math.MaxInt8,
		Aint16:  math.MaxInt16,
		Aint32:  math.MaxInt32,
		Aint64:  math.MaxInt64,
		Aint:    math.MaxInt,
		Auint8:  math.MaxUint8,
		Auint16: math.MaxUint16,
		Auint32: math.MaxUint32,
		Auint64: math.MaxInt, // math.MaxUint64 is too large to be represented as an int64
		Auint:   math.MaxInt, // math.MaxUint is too large to be represented as an int
		B:       2.1,
		C:       "Hello, Flyte",
		D:       false,
		E:       []int{0, 1, 2, -1, -2},
		F:       []FlyteFile{flyteFile},
		G:       [][]int{{0}, {1}, {-1}},
		H:       []map[int]bool{{0: false}, {1: true}, {-1: true}},
		I:       map[int]bool{0: false, 1: true, -1: false},
		J: map[int]FlyteFile{
			0:  flyteFile,
			1:  flyteFile,
			-1: flyteFile,
		},
		K: map[int][]int{
			0: {0, 1, -1},
		},
		L: map[int]map[int]int{
			1: {-1: 0},
		},
		M: map[string]string{
			"key": "value",
		},
		N:     flyteFile,
		O:     flyteDirectory,
		Inner: innerDC,
	}
	return dc
}

func TestResolveAttrPathInBinary(t *testing.T) {
	// Helper function to convert a map to msgpack bytes and then to BinaryIDL
	toMsgpackBytes := func(m any) []byte {
		msgpackBytes, err := msgpack.Marshal(m)
		assert.NoError(t, err)
		return msgpackBytes
	}
	toLiteralCollectionWithMsgpackBytes := func(collection []any) *core.Literal {
		literals := make([]*core.Literal, len(collection))
		for i, v := range collection {
			resolvedBinaryBytes, _ := msgpack.Marshal(v)
			literals[i] = constructResolvedBinary(resolvedBinaryBytes, coreutils.MESSAGEPACK)
		}
		return &core.Literal{
			Value: &core.Literal_Collection{
				Collection: &core.LiteralCollection{
					Literals: literals,
				},
			},
		}
	}
	fromLiteralCollectionWithMsgpackBytes := func(lv *core.Literal) []any {
		literals := lv.GetCollection().GetLiterals()
		collection := make([]any, len(literals))
		for i, l := range literals {
			var v any
			_ = msgpack.Unmarshal(l.GetScalar().GetBinary().GetValue(), &v)
			collection[i] = v
		}
		return collection
	}

	flyteFile := FlyteFile{
		"path": "s3://my-s3-bucket/example.txt",
	}

	flyteDirectory := FlyteDirectory{
		"path": "s3://my-s3-bucket/s3_flyte_dir",
	}

	nestedDC := createNestedDC()
	literalNestedDC := &core.Literal{
		Value: &core.Literal_Scalar{
			Scalar: &core.Scalar{
				Value: &core.Scalar_Binary{
					Binary: &core.Binary{
						Value: toMsgpackBytes(nestedDC),
						Tag:   "msgpack",
					},
				},
			},
		},
	}

	args := []struct {
		literal  *core.Literal
		path     []*core.PromiseAttribute
		expected *core.Literal
		hasError bool
	}{
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Aint8",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxInt8,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Aint16",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxInt16,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Aint32",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxInt32,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Aint64",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxInt64,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Aint",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxInt,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Auint8",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxUint8,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Auint16",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxUint16,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Auint32",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxUint32,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Auint64",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxInt,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Auint",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: math.MaxInt,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "B",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_FloatValue{
									FloatValue: 2.1,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "C",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_StringValue{
									StringValue: "Hello, Flyte",
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "D",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Boolean{
									Boolean: false,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "E",
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{0, 1, 2, -1, -2}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "F",
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{flyteFile}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "G",
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{[]int{0}, []int{1}, []int{-1}}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "H",
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{map[int]bool{0: false}, map[int]bool{1: true},
				map[int]bool{-1: true}}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "I",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(map[int]bool{0: false, 1: true, -1: false}),
								Tag:   "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "J",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(
									map[int]FlyteFile{
										0:  flyteFile,
										1:  flyteFile,
										-1: flyteFile,
									}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "K",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(
									map[int][]int{
										0: {0, 1, -1},
									}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "L",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(
									map[int]map[int]int{
										1: {-1: 0},
									}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "M",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(
									map[string]string{
										"key": "value",
									}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "N",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(flyteFile),
								Tag:   "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "O",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(flyteDirectory),
								Tag:   "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(nestedDC.Inner),
								Tag:   "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "A",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: -1,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "B",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_FloatValue{
									FloatValue: -2.1,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "C",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_StringValue{
									StringValue: "Hello, Flyte",
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "D",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Boolean{
									Boolean: false,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "E",
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{0, 1, 2, -1, -2}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "F",
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{flyteFile}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "G",
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{[]int{0}, []int{1}, []int{-1}}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "G",
					},
				},
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 0,
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{0}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "G",
					},
				},
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 2,
					},
				},
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 0,
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Primitive{
							Primitive: &core.Primitive{
								Value: &core.Primitive_Integer{
									Integer: -1,
								},
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "H",
					},
				},
			},
			expected: toLiteralCollectionWithMsgpackBytes([]any{
				map[int]bool{0: false},
				map[int]bool{1: true},
				map[int]bool{-1: true},
			}),
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "I",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(map[int]bool{0: false, 1: true, -1: false}),
								Tag:   "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "J",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(map[int]FlyteFile{
									0:  flyteFile,
									1:  flyteFile,
									-1: flyteFile,
								}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "K",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(
									map[int][]int{
										0: {0, 1, -1},
									}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "L",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(
									map[int]map[int]int{
										1: {-1: 0},
									}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "M",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(
									map[string]string{
										"key": "value",
									}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "N",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(flyteFile),
								Tag:   "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		{
			literal: literalNestedDC,
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "Inner",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "O",
					},
				},
			},
			expected: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(flyteDirectory),
								Tag:   "msgpack",
							},
						},
					},
				},
			},
			hasError: false,
		},
		// - exception case with non-existing key in nested map
		{
			literal: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(map[string]any{
									"foo": map[string]any{
										"bar": int64(42),
										"baz": map[string]any{
											"qux":  3.14,
											"quux": "str",
										},
									},
								}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			// Test accessing a non-existing key in the nested map
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "baz",
					},
				},
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "unknown",
					},
				},
			},
			expected: &core.Literal{},
			hasError: true,
		},
		// - exception case with out-of-range index in list
		{
			literal: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Binary{
							Binary: &core.Binary{
								Value: toMsgpackBytes(map[string]any{
									"foo": []any{int64(42), 3.14, "str"},
								}),
								Tag: "msgpack",
							},
						},
					},
				},
			},
			// Test accessing an out-of-range index in the list
			path: []*core.PromiseAttribute{
				{
					Value: &core.PromiseAttribute_StringValue{
						StringValue: "foo",
					},
				},
				{
					Value: &core.PromiseAttribute_IntValue{
						IntValue: 10,
					},
				},
			},
			expected: &core.Literal{},
			hasError: true,
		},
	}

	ctx := context.Background()
	for i, arg := range args {
		resolved, err := resolveAttrPathInPromise(ctx, nil, "", arg.literal, arg.path)
		if arg.hasError {
			assert.Error(t, err, i)
			assert.ErrorContains(t, err, errors.PromiseAttributeResolveError, i)
		} else {
			var expectedValue, actualValue any

			// Helper function to unmarshal a Binary Literal into an any or a primitive type
			unmarshalBinaryLiteral := func(literal *core.Literal) (any, error) {
				if scalar, ok := literal.GetValue().(*core.Literal_Scalar); ok {
					if binary, ok := scalar.Scalar.GetValue().(*core.Scalar_Binary); ok {
						var value any
						err := msgpack.Unmarshal(binary.Binary.GetValue(), &value)
						return value, err
					}
					if primitive, ok := scalar.Scalar.GetValue().(*core.Scalar_Primitive); ok {
						if str, ok := primitive.Primitive.GetValue().(*core.Primitive_StringValue); ok {
							return str.StringValue, nil
						} else if integer, ok := primitive.Primitive.GetValue().(*core.Primitive_Integer); ok {
							return integer.Integer, nil
						} else if boolean, ok := primitive.Primitive.GetValue().(*core.Primitive_Boolean); ok {
							return boolean.Boolean, nil
						} else if float, ok := primitive.Primitive.GetValue().(*core.Primitive_FloatValue); ok {
							return float.FloatValue, nil
						} else {
							return nil, fmt.Errorf("invalid primitive")
						}
					}
				}
				return nil, fmt.Errorf("invalid literal")
			}

			if arg.expected.GetCollection() != nil {
				expectedValue = fromLiteralCollectionWithMsgpackBytes(arg.expected)
			} else {
				expectedValue, err = unmarshalBinaryLiteral(arg.expected)
				if err != nil {
					t.Fatalf("Failed to unmarshal expected value in test case %d: %v", i, err)
				}
			}

			if resolved.GetCollection() != nil {
				actualValue = fromLiteralCollectionWithMsgpackBytes(resolved)
			} else {
				actualValue, err = unmarshalBinaryLiteral(resolved)
				if err != nil {
					t.Fatalf("Failed to unmarshal resolved value in test case %d: %v", i, err)
				}
			}

			if !reflect.DeepEqual(expectedValue, actualValue) {
				t.Fatalf("Test case %d: %+v %+v Expected %+v, but got %+v", i, reflect.TypeOf(expectedValue), reflect.TypeOf(actualValue), expectedValue, actualValue)
			}
		}
	}
}

func TestResolveAttrPathInBinaryIsDeterministic(t *testing.T) {
	// Structs keep their field order when encoded, like the dataclasses flytekit serializes.
	type nestedInnerSpec struct {
		W int `msgpack:"w"`
		X int `msgpack:"x"`
		Y int `msgpack:"y"`
		Z int `msgpack:"z"`
	}
	type innerSpec struct {
		A nestedInnerSpec `msgpack:"a"`
		B nestedInnerSpec `msgpack:"b"`
	}
	type spec struct {
		A    innerSpec   `msgpack:"a"`
		List []innerSpec `msgpack:"list"`
	}

	toMsgpackBytes := func(v any) []byte {
		b, err := msgpack.Marshal(v)
		assert.NoError(t, err)
		return b
	}
	str := func(s string) *core.PromiseAttribute {
		return &core.PromiseAttribute{Value: &core.PromiseAttribute_StringValue{StringValue: s}}
	}
	idx := func(i int32) *core.PromiseAttribute {
		return &core.PromiseAttribute{Value: &core.PromiseAttribute_IntValue{IntValue: i}}
	}

	value := spec{
		A: innerSpec{A: nestedInnerSpec{W: 0, X: 1, Y: 2, Z: 3}, B: nestedInnerSpec{W: 4, X: 5, Y: 6, Z: 7}},
		List: []innerSpec{
			{A: nestedInnerSpec{W: 8, X: 9, Y: 10, Z: 11}, B: nestedInnerSpec{W: 12, X: 13, Y: 14, Z: 15}},
			{A: nestedInnerSpec{W: 16, X: 17, Y: 18, Z: 19}, B: nestedInnerSpec{W: 20, X: 21, Y: 22, Z: 23}},
		},
	}
	binaryIDL := &core.Binary{Value: toMsgpackBytes(value), Tag: coreutils.MESSAGEPACK}

	// Values of every msgpack format that have to be skipped to reach the attribute after them.
	bigMap := map[string]int{}
	bigList := make([]any, 20)
	for i := range bigList {
		bigMap[fmt.Sprintf("k%d", i)] = i
		bigList[i] = i
	}
	mixed := []any{
		nil, true, false, 1, -1, -200, 300, -70000, 70000, int64(math.MinInt64), uint64(math.MaxUint64),
		float32(1.5), 2.5, "s", strings.Repeat("a", 40), strings.Repeat("b", 300), strings.Repeat("c", 70000),
		[]byte("bin"), bytes.Repeat([]byte("d"), 300), bytes.Repeat([]byte("e"), 70000),
		time.Unix(1, 0), time.Unix(1<<34, 0), time.Unix(1<<34, 1),
		bigList, bigMap, map[string]any{"nested": []any{"x", map[string]any{"y": nil}}},
	}
	mixedElements := make([][]byte, len(mixed))
	for i, m := range mixed {
		mixedElements[i] = toMsgpackBytes(m)
	}
	// Assemble {"mixed": [...], "target": value.A} from the encoded elements, so that the expected bytes of
	// bigMap don't depend on another (randomly ordered) encoding of it.
	mixedBytes := append([]byte{0x82}, toMsgpackBytes("mixed")...)
	mixedBytes = append(mixedBytes, 0xdc, 0, byte(len(mixed))) // #nosec G115
	mixedBytes = append(mixedBytes, bytes.Join(mixedElements, nil)...)
	mixedBytes = append(mixedBytes, toMsgpackBytes("target")...)
	mixedBytes = append(mixedBytes, toMsgpackBytes(value.A)...)
	mixedIDL := &core.Binary{Value: mixedBytes, Tag: coreutils.MESSAGEPACK}

	cases := []struct {
		name     string
		binary   *core.Binary
		path     []*core.PromiseAttribute
		expected [][]byte
	}{
		{"dataclass attribute", binaryIDL, []*core.PromiseAttribute{str("a")}, [][]byte{toMsgpackBytes(value.A)}},
		{"nested dataclass attribute", binaryIDL, []*core.PromiseAttribute{str("a"), str("b")}, [][]byte{toMsgpackBytes(value.A.B)}},
		{"list element", binaryIDL, []*core.PromiseAttribute{str("list"), idx(1)}, [][]byte{toMsgpackBytes(value.List[1])}},
		{"list of dataclasses", binaryIDL, []*core.PromiseAttribute{str("list")}, [][]byte{toMsgpackBytes(value.List[0]), toMsgpackBytes(value.List[1])}},
		{"attribute after values of every format", mixedIDL, []*core.PromiseAttribute{str("target")}, [][]byte{toMsgpackBytes(value.A)}},
		{"list of values of every format", mixedIDL, []*core.PromiseAttribute{str("mixed")}, mixedElements},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Go randomizes map iteration order, so a single call could match by chance.
			for i := 0; i < 20; i++ {
				resolved, err := resolveAttrPathInBinary("", c.binary, c.path)
				assert.NoError(t, err)

				var actual [][]byte
				if collection := resolved.GetCollection(); collection != nil {
					for _, l := range collection.GetLiterals() {
						actual = append(actual, l.GetScalar().GetBinary().GetValue())
					}
				} else {
					actual = [][]byte{resolved.GetScalar().GetBinary().GetValue()}
				}
				if !assert.Equal(t, c.expected, actual, "attempt %d", i) {
					return
				}
			}
		})
	}
}

func TestConvertInterfaceToLiteralScalarBigUint64(t *testing.T) {
	// Test the conversion of uint64 to a literal scalar
	args := []struct {
		value        interface{}
		expectedType *core.Scalar_Primitive
		hasError     bool
	}{
		{
			value:        uint64(math.MaxInt64 + 1),
			expectedType: nil,
			hasError:     true,
		},
		{
			value:        uint(math.MaxInt + 1),
			expectedType: nil,
			hasError:     true,
		},
		{
			value: "abc",
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_StringValue{StringValue: "abc"},
				},
			},
			hasError: false,
		},
		{
			value: uint8(255),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_Integer{Integer: 255},
				},
			},
			hasError: false,
		},
		{
			value: uint16(65535),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_Integer{Integer: 65535},
				},
			},
			hasError: false,
		},
		{
			value: uint32(4294967295),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_Integer{Integer: 4294967295},
				},
			},
			hasError: false,
		},
		{
			value: int8(-128),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_Integer{Integer: -128},
				},
			},
			hasError: false,
		},
		{
			value: int16(-32768),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_Integer{Integer: -32768},
				},
			},
			hasError: false,
		},
		{
			value: int32(-2147483648),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_Integer{Integer: -2147483648},
				},
			},
			hasError: false,
		},
		{
			value: int64(-9223372036854775808),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_Integer{Integer: -9223372036854775808},
				},
			},
			hasError: false,
		},
		{
			value: float32(1.0),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_FloatValue{FloatValue: 1.0},
				},
			},
			hasError: false,
		},
		{
			value: -math.MaxFloat32,
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_FloatValue{FloatValue: -math.MaxFloat32},
				},
			},
			hasError: false,
		},
		{
			value: math.MaxFloat32 + 1,
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_FloatValue{FloatValue: math.MaxFloat32 + 1},
				},
			},
			hasError: false,
		},
		{
			value: float64(3.141592653589793),
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_FloatValue{FloatValue: 3.141592653589793},
				},
			},
			hasError: false,
		},
		{
			value: math.MaxFloat64,
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_FloatValue{FloatValue: math.MaxFloat64},
				},
			},
			hasError: false,
		},
		{
			value: true,
			expectedType: &core.Scalar_Primitive{
				Primitive: &core.Primitive{
					Value: &core.Primitive_Boolean{Boolean: true},
				},
			},
			hasError: false,
		},
	}

	for _, arg := range args {
		converted, err := convertInterfaceToLiteralScalar("", arg.value)
		if arg.hasError {
			assert.Error(t, err)
			assert.ErrorContains(t, err, errors.InvalidPrimitiveType)
		} else {
			assert.NoError(t, err)
			assert.True(t, proto.Equal(arg.expectedType.Primitive, converted.Scalar.GetPrimitive()))
		}
	}
}
