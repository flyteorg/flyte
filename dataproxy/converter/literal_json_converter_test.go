package converter

import (
	"context"
	"encoding/base64"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
)

// makeVariableMap is a test helper that creates a VariableMap from a map of key->Variable
func makeVariableMap(variables map[string]*core.Variable) *core.VariableMap {
	entries := make([]*core.VariableEntry, 0, len(variables))
	for key, value := range variables {
		entries = append(entries, &core.VariableEntry{
			Key:   key,
			Value: value,
		})
	}
	return &core.VariableMap{Variables: entries}
}

func TestLiteralsToJsonSchema(t *testing.T) {
	t.Run("mismatched lengths, should pass and return json schema", func(t *testing.T) {
		literals := []*task.NamedLiteral{
			{Name: "test", Value: &core.Literal{Value: &core.Literal_Scalar{Scalar: &core.Scalar{Value: &core.Scalar_Primitive{Primitive: &core.Primitive{Value: &core.Primitive_StringValue{StringValue: "test_string value"}}}}}}},
		}
		variableMap := makeVariableMap(map[string]*core.Variable{
			"test":  {Description: "description", Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_STRING}}},
			"test2": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_INTEGER}}},
		})

		resp, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		// Check RSJF structure
		schema := resp.AsMap()
		assert.Equal(t, "object", schema["type"])
		assert.Contains(t, schema, "properties")

		// Check field in properties
		properties := schema["properties"].(map[string]any)
		testField := properties["test"].(map[string]any)
		assert.Equal(t, "string", testField["type"])
		assert.Equal(t, "test_string value", testField["default"])
		assert.Equal(t, "description", testField["description"])
	})

	t.Run("literal with no matching variable is skipped, shared ones preserved", func(t *testing.T) {
		// Re-converting a run's inputs against a *different* task version (the
		// launch-form version selector). The original run had {name, count}; the
		// target version only declares {name}. The extra `count` literal must be
		// skipped rather than failing the whole conversion, so `name` survives the
		// switch. Regression guard for the asymmetric version-switch input loss.
		literals := []*task.NamedLiteral{
			{Name: "name", Value: &core.Literal{Value: &core.Literal_Scalar{Scalar: &core.Scalar{Value: &core.Scalar_Primitive{Primitive: &core.Primitive{Value: &core.Primitive_StringValue{StringValue: "kept"}}}}}}},
			{Name: "count", Value: &core.Literal{Value: &core.Literal_Scalar{Scalar: &core.Scalar{Value: &core.Scalar_Primitive{Primitive: &core.Primitive{Value: &core.Primitive_Integer{Integer: 5}}}}}}},
		}
		variableMap := makeVariableMap(map[string]*core.Variable{
			"name": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_STRING}}},
		})

		resp, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		properties := resp.AsMap()["properties"].(map[string]any)
		require.Contains(t, properties, "name")
		assert.Equal(t, "kept", properties["name"].(map[string]any)["default"])
		assert.NotContains(t, properties, "count")
	})

	t.Run("string literal", func(t *testing.T) {
		literals := []*task.NamedLiteral{
			{
				Name: "test_string",
				Value: &core.Literal{
					Value: &core.Literal_Scalar{
						Scalar: &core.Scalar{
							Value: &core.Scalar_Primitive{
								Primitive: &core.Primitive{
									Value: &core.Primitive_StringValue{
										StringValue: "hello world",
									},
								},
							},
						},
					},
				},
			},
		}
		variableMap := makeVariableMap(map[string]*core.Variable{
			"test_string": {
				Type: &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: core.SimpleType_STRING},
				},
				Description: "A test string",
			},
		})

		result, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		schema := result.AsMap()
		assert.Equal(t, "object", schema["type"])

		properties := schema["properties"].(map[string]any)
		testStringField := properties["test_string"].(map[string]any)
		assert.Equal(t, "string", testStringField["type"])
		assert.Equal(t, "hello world", testStringField["default"])
		assert.Equal(t, "A test string", testStringField["description"])
	})

	t.Run("integer literal", func(t *testing.T) {
		literals := []*task.NamedLiteral{
			{
				Name: "test_int",
				Value: &core.Literal{
					Value: &core.Literal_Scalar{
						Scalar: &core.Scalar{
							Value: &core.Scalar_Primitive{
								Primitive: &core.Primitive{
									Value: &core.Primitive_Integer{
										Integer: 42,
									},
								},
							},
						},
					},
				},
			},
		}
		variableMap := makeVariableMap(map[string]*core.Variable{
			"test_int": {
				Type: &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: core.SimpleType_INTEGER},
				},
				Description: "A test integer",
			},
		})

		literalsToJsonResult, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		schema := literalsToJsonResult.AsMap()
		assert.Equal(t, "object", schema["type"])

		properties := schema["properties"].(map[string]any)
		testIntField := properties["test_int"].(map[string]any)
		assert.Equal(t, "integer", testIntField["type"])
		assert.InDelta(t, float64(42), testIntField["default"], 0.001)
		assert.Equal(t, "A test integer", testIntField["description"])

		jsonToLiteralsResult, err := LaunchFormJsonToLiterals(context.Background(), literalsToJsonResult)
		if err != nil {
			t.Fatalf("failed to transform JSON to literals: %v", err)
		}

		// Validate the output
		assert.Len(t, jsonToLiteralsResult, 1)
		assert.Equal(t, "test_int", jsonToLiteralsResult[0].GetName())
		assert.NotNil(t, jsonToLiteralsResult[0].GetValue())
		assert.Equal(t, int64(42), jsonToLiteralsResult[0].GetValue().GetScalar().GetPrimitive().GetInteger())
	})

	t.Run("float literal", func(t *testing.T) {
		literals := []*task.NamedLiteral{
			{
				Name: "test_float",
				Value: &core.Literal{
					Value: &core.Literal_Scalar{
						Scalar: &core.Scalar{
							Value: &core.Scalar_Primitive{
								Primitive: &core.Primitive{
									Value: &core.Primitive_FloatValue{
										FloatValue: 3.14,
									},
								},
							},
						},
					},
				},
			},
		}
		variableMap := makeVariableMap(map[string]*core.Variable{
			"test_float": {
				Type: &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: core.SimpleType_FLOAT},
				},
				Description: "A test float",
			},
		})

		literalsToJsonResult, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		schema := literalsToJsonResult.AsMap()
		assert.Equal(t, "object", schema["type"])

		properties := schema["properties"].(map[string]any)
		testFloatField := properties["test_float"].(map[string]any)
		assert.Equal(t, "number", testFloatField["type"])
		assert.Equal(t, "float", testFloatField["format"])
		assert.InDelta(t, 3.14, testFloatField["default"], 0.001)
		assert.Equal(t, "A test float", testFloatField["description"])

		jsonToLiteralsResult, err := LaunchFormJsonToLiterals(context.Background(), literalsToJsonResult)
		if err != nil {
			t.Fatalf("failed to transform JSON to literals: %v", err)
		}

		// Validate the output
		assert.Len(t, jsonToLiteralsResult, 1)
		assert.Equal(t, "test_float", jsonToLiteralsResult[0].GetName())
		assert.NotNil(t, jsonToLiteralsResult[0].GetValue())
		assert.InDelta(t, 3.14, jsonToLiteralsResult[0].GetValue().GetScalar().GetPrimitive().GetFloatValue(), 0.001)
	})

	t.Run("boolean literal", func(t *testing.T) {
		literals := []*task.NamedLiteral{
			{
				Name: "test_bool",
				Value: &core.Literal{
					Value: &core.Literal_Scalar{
						Scalar: &core.Scalar{
							Value: &core.Scalar_Primitive{
								Primitive: &core.Primitive{
									Value: &core.Primitive_Boolean{
										Boolean: true,
									},
								},
							},
						},
					},
				},
			},
		}
		variableMap := makeVariableMap(map[string]*core.Variable{
			"test_bool": {
				Type: &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: core.SimpleType_BOOLEAN},
				},
				Description: "A test boolean",
			},
		})

		literalsToJsonResult, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		schema := literalsToJsonResult.AsMap()
		assert.Equal(t, "object", schema["type"])

		properties := schema["properties"].(map[string]any)
		testBoolField := properties["test_bool"].(map[string]any)
		assert.Equal(t, "boolean", testBoolField["type"])
		assert.Equal(t, true, testBoolField["default"])
		assert.Equal(t, "A test boolean", testBoolField["description"])

		jsonToLiteralsResult, err := LaunchFormJsonToLiterals(context.Background(), literalsToJsonResult)
		if err != nil {
			t.Fatalf("failed to transform JSON to literals: %v", err)
		}

		// Validate the output
		assert.Len(t, jsonToLiteralsResult, 1)
		assert.Equal(t, "test_bool", jsonToLiteralsResult[0].GetName())
		assert.NotNil(t, jsonToLiteralsResult[0].GetValue())
		assert.True(t, jsonToLiteralsResult[0].GetValue().GetScalar().GetPrimitive().GetBoolean())
	})

	t.Run("datetime literal", func(t *testing.T) {
		now := time.Now()
		literals := []*task.NamedLiteral{
			{
				Name: "test_datetime",
				Value: &core.Literal{
					Value: &core.Literal_Scalar{
						Scalar: &core.Scalar{
							Value: &core.Scalar_Primitive{
								Primitive: &core.Primitive{
									Value: &core.Primitive_Datetime{
										Datetime: timestamppb.New(now),
									},
								},
							},
						},
					},
				},
			},
		}
		variableMap := makeVariableMap(map[string]*core.Variable{
			"test_datetime": {
				Type: &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: core.SimpleType_DATETIME},
				},
				Description: "A test datetime",
			},
		})

		literalsToJsonResult, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		schema := literalsToJsonResult.AsMap()
		assert.Equal(t, "object", schema["type"])

		properties := schema["properties"].(map[string]any)
		testDatetimeField := properties["test_datetime"].(map[string]any)
		assert.Equal(t, "string", testDatetimeField["type"])
		assert.Equal(t, "datetime", testDatetimeField["format"])
		assert.Equal(t, now.UTC().Format(time.RFC3339Nano), testDatetimeField["default"])
		assert.Equal(t, "A test datetime", testDatetimeField["description"])

		jsonToLiteralsResult, err := LaunchFormJsonToLiterals(context.Background(), literalsToJsonResult)
		if err != nil {
			t.Fatalf("failed to transform JSON to literals: %v", err)
		}

		// Validate the output
		assert.Len(t, jsonToLiteralsResult, 1)
		assert.Equal(t, "test_datetime", jsonToLiteralsResult[0].GetName())
		assert.NotNil(t, jsonToLiteralsResult[0].GetValue())
		resultTime := jsonToLiteralsResult[0].GetValue().GetScalar().GetPrimitive().GetDatetime().AsTime()
		assert.Equal(t, now.UTC().Format(time.RFC3339Nano), resultTime.UTC().Format(time.RFC3339Nano))
	})

	t.Run("duration literal", func(t *testing.T) {
		duration := time.Hour + 30*time.Minute
		literals := []*task.NamedLiteral{
			{
				Name: "test_duration",
				Value: &core.Literal{
					Value: &core.Literal_Scalar{
						Scalar: &core.Scalar{
							Value: &core.Scalar_Primitive{
								Primitive: &core.Primitive{
									Value: &core.Primitive_Duration{
										Duration: durationpb.New(duration),
									},
								},
							},
						},
					},
				},
			},
		}
		variableMap := makeVariableMap(map[string]*core.Variable{
			"test_duration": {
				Type: &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: core.SimpleType_DURATION},
				},
				Description: "A test duration",
			},
		})

		literalsToJsonResult, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		schema := literalsToJsonResult.AsMap()
		assert.Equal(t, "object", schema["type"])

		properties := schema["properties"].(map[string]any)
		testDurationField := properties["test_duration"].(map[string]any)
		assert.Equal(t, "string", testDurationField["type"])
		assert.Equal(t, "duration", testDurationField["format"])
		assert.Equal(t, duration.String(), testDurationField["default"])
		assert.Equal(t, "A test duration", testDurationField["description"])

		jsonToLiteralsResult, err := LaunchFormJsonToLiterals(context.Background(), literalsToJsonResult)
		if err != nil {
			t.Fatalf("failed to transform JSON to literals: %v", err)
		}

		// Validate the output
		assert.Len(t, jsonToLiteralsResult, 1)
		assert.Equal(t, "test_duration", jsonToLiteralsResult[0].GetName())
		assert.NotNil(t, jsonToLiteralsResult[0].GetValue())
		resultDuration := jsonToLiteralsResult[0].GetValue().GetScalar().GetPrimitive().GetDuration().AsDuration()
		assert.Equal(t, duration, resultDuration)
	})

	t.Run("generic struct", func(t *testing.T) {
		literals, variableMap := createSimpleDataclassLiteralSingleType()

		literalsToJsonResult, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
		require.NoError(t, err)

		schema := literalsToJsonResult.AsMap()
		assert.Equal(t, "object", schema["type"])

		properties := schema["properties"].(map[string]any)
		testStructField := properties["test_struct"].(map[string]any)
		assert.Equal(t, "object", testStructField["type"])
		assert.Equal(t, "A test struct", testStructField["description"])
		assert.Equal(t, map[string]interface{}{
			"field1": map[string]interface{}{
				"type": "string",
			},
		}, testStructField["properties"])
		assert.Equal(t, []interface{}{"field1"}, testStructField["required"])
		assert.Equal(t, map[string]interface{}{
			"field1": "value1",
		}, testStructField["default"])
	})
}

func TestLiteralTypeToJsonSchema(t *testing.T) {
	t.Run("nil literal type", func(t *testing.T) {
		result, err := literalTypeToJsonSchema(context.Background(), nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]interface{}{"type": "null"}, result)
	})

	t.Run("simple types", func(t *testing.T) {
		testCases := []struct {
			simpleType core.SimpleType
			expected   map[string]interface{}
		}{
			{core.SimpleType_STRING, map[string]interface{}{"type": "string"}},
			{core.SimpleType_INTEGER, map[string]interface{}{"type": "integer"}},
			{core.SimpleType_FLOAT, map[string]interface{}{"type": "number", "format": "float"}},
			{core.SimpleType_BOOLEAN, map[string]interface{}{"type": "boolean"}},
			{core.SimpleType_DATETIME, map[string]interface{}{"type": "string", "format": "datetime"}},
			{core.SimpleType_DURATION, map[string]interface{}{"type": "string", "format": "duration"}},
			{core.SimpleType_BINARY, map[string]interface{}{"format": "binary", "type": "string"}},
			{core.SimpleType_ERROR, map[string]interface{}{"format": "error", "type": "string"}},
			{core.SimpleType_NONE, map[string]interface{}{"type": "null"}},
		}

		for _, tc := range testCases {
			t.Run(tc.simpleType.String(), func(t *testing.T) {
				literalType := &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: tc.simpleType},
				}
				result, err := literalTypeToJsonSchema(context.Background(), literalType)
				require.NoError(t, err)
				assert.Equal(t, tc.expected, result)
			})
		}
	})

	t.Run("blob type", func(t *testing.T) {
		literalType := &core.LiteralType{
			Type: &core.LiteralType_Blob{
				Blob: &core.BlobType{
					Dimensionality: core.BlobType_SINGLE,
					Format:         "csv",
				},
			},
		}
		result, err := literalTypeToJsonSchema(context.Background(), literalType)
		require.NoError(t, err)
		assert.Equal(t, "object", result["type"])
		assert.Equal(t, "blob", result["format"])

		properties := result["properties"].(map[string]any)
		assert.Contains(t, properties, "uri")
		assert.Contains(t, properties, "format")
		assert.Contains(t, properties, "dimensionality")

		formatProp := properties["format"].(map[string]any)
		assert.Equal(t, "csv", formatProp["default"])

		dimProp := properties["dimensionality"].(map[string]any)
		assert.Equal(t, "SINGLE", dimProp["default"])
	})

	t.Run("collection type", func(t *testing.T) {
		literalType := &core.LiteralType{
			Type: &core.LiteralType_CollectionType{
				CollectionType: &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: core.SimpleType_STRING},
				},
			},
		}
		result, err := literalTypeToJsonSchema(context.Background(), literalType)
		require.NoError(t, err)
		assert.Equal(t, "array", result["type"])
		items := result["items"].(map[string]any)
		assert.Equal(t, "string", items["type"])
	})

	t.Run("map type", func(t *testing.T) {
		literalType := &core.LiteralType{
			Type: &core.LiteralType_MapValueType{
				MapValueType: &core.LiteralType{
					Type: &core.LiteralType_Simple{Simple: core.SimpleType_INTEGER},
				},
			},
		}
		result, err := literalTypeToJsonSchema(context.Background(), literalType)
		require.NoError(t, err)
		assert.Equal(t, "object", result["type"])
		additionalProps := result["additionalProperties"].(map[string]any)
		assert.Equal(t, "integer", additionalProps["type"])
	})

	t.Run("enum type", func(t *testing.T) {
		literalType := &core.LiteralType{
			Type: &core.LiteralType_EnumType{
				EnumType: &core.EnumType{
					Values: []string{"RED", "GREEN", "BLUE"},
				},
			},
		}
		result, err := literalTypeToJsonSchema(context.Background(), literalType)
		require.NoError(t, err)
		assert.Equal(t, "string", result["type"])
		assert.Equal(t, []any{"RED", "GREEN", "BLUE"}, result["enum"])
	})
}

func TestJSONValuesToLiterals(t *testing.T) {
	t.Run("basic types", func(t *testing.T) {
		variableMap := makeVariableMap(map[string]*core.Variable{
			"str":  {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_STRING}}},
			"num":  {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_INTEGER}}},
			"bool": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_BOOLEAN}}},
		})

		values, err := structpb.NewStruct(map[string]any{
			"str":  "hello",
			"num":  42,
			"bool": true,
		})
		require.NoError(t, err)

		literals, err := JSONValuesToLiterals(context.Background(), variableMap, values)
		require.NoError(t, err)
		assert.Len(t, literals, 3)

		// Find each literal by name and verify
		for _, lit := range literals {
			switch lit.Name {
			case "str":
				assert.Equal(t, "hello", lit.Value.GetScalar().GetPrimitive().GetStringValue())
			case "num":
				assert.Equal(t, int64(42), lit.Value.GetScalar().GetPrimitive().GetInteger())
			case "bool":
				assert.Equal(t, true, lit.Value.GetScalar().GetPrimitive().GetBoolean())
			}
		}
	})

	t.Run("missing required field", func(t *testing.T) {
		variableMap := makeVariableMap(map[string]*core.Variable{
			"required_field": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_STRING}}},
		})

		values, err := structpb.NewStruct(map[string]any{})
		require.NoError(t, err)

		_, err = JSONValuesToLiterals(context.Background(), variableMap, values)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing value for variable")
	})

	t.Run("nil variableMap is treated as empty (no inputs)", func(t *testing.T) {
		// A task with no declared inputs has a nil variableMap; this should
		// yield no literals rather than erroring.
		empty, err := structpb.NewStruct(map[string]any{})
		require.NoError(t, err)
		literals, err := JSONValuesToLiterals(context.Background(), nil, empty)
		require.NoError(t, err)
		assert.Empty(t, literals)

		// Any provided values have no matching variable, so they're ignored.
		values, err := structpb.NewStruct(map[string]any{"foo": "bar"})
		require.NoError(t, err)
		literals, err = JSONValuesToLiterals(context.Background(), nil, values)
		require.NoError(t, err)
		assert.Empty(t, literals)
	})

	t.Run("nil values", func(t *testing.T) {
		variableMap := makeVariableMap(map[string]*core.Variable{
			"test": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_STRING}}},
		})

		_, err := JSONValuesToLiterals(context.Background(), variableMap, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "values cannot be nil")
	})

	t.Run("fractional value for integer is rejected", func(t *testing.T) {
		variableMap := makeVariableMap(map[string]*core.Variable{
			"num": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_INTEGER}}},
		})

		values, err := structpb.NewStruct(map[string]any{"num": 2.5})
		require.NoError(t, err)

		_, err = JSONValuesToLiterals(context.Background(), variableMap, values)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a whole number")
	})

	t.Run("integer outside int64 range is rejected", func(t *testing.T) {
		variableMap := makeVariableMap(map[string]*core.Variable{
			"num": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_INTEGER}}},
		})

		// math.MaxInt64 is not representable as a JSON (float64) number; it rounds up to 2^63.
		for _, v := range []float64{float64(math.MaxInt64), 1e19, -1e19} {
			values, err := structpb.NewStruct(map[string]any{"num": v})
			require.NoError(t, err)

			_, err = JSONValuesToLiterals(context.Background(), variableMap, values)
			require.Error(t, err, "value %v", v)
			assert.Contains(t, err.Error(), "out of range")
		}

		values, err := structpb.NewStruct(map[string]any{"num": float64(math.MinInt64)})
		require.NoError(t, err)
		literals, err := JSONValuesToLiterals(context.Background(), variableMap, values)
		require.NoError(t, err)
		require.Len(t, literals, 1)
		assert.Equal(t, int64(math.MinInt64), literals[0].GetValue().GetScalar().GetPrimitive().GetInteger())
	})

	t.Run("int or float union keeps fractional value", func(t *testing.T) {
		variableMap := makeVariableMap(map[string]*core.Variable{
			"num": {Type: &core.LiteralType{Type: &core.LiteralType_UnionType{UnionType: &core.UnionType{
				Variants: []*core.LiteralType{
					{Type: &core.LiteralType_Simple{Simple: core.SimpleType_INTEGER}},
					{Type: &core.LiteralType_Simple{Simple: core.SimpleType_FLOAT}},
				},
			}}}},
		})

		values, err := structpb.NewStruct(map[string]any{"num": 2.5})
		require.NoError(t, err)

		literals, err := JSONValuesToLiterals(context.Background(), variableMap, values)
		require.NoError(t, err)
		require.Len(t, literals, 1)
		union := literals[0].GetValue().GetScalar().GetUnion()
		require.NotNil(t, union)
		assert.Equal(t, core.SimpleType_FLOAT, union.GetType().GetSimple())
		assert.Equal(t, 2.5, union.GetValue().GetScalar().GetPrimitive().GetFloatValue())

		values, err = structpb.NewStruct(map[string]any{"num": 3})
		require.NoError(t, err)

		literals, err = JSONValuesToLiterals(context.Background(), variableMap, values)
		require.NoError(t, err)
		require.Len(t, literals, 1)
		union = literals[0].GetValue().GetScalar().GetUnion()
		require.NotNil(t, union)
		assert.Equal(t, core.SimpleType_INTEGER, union.GetType().GetSimple())
		assert.Equal(t, int64(3), union.GetValue().GetScalar().GetPrimitive().GetInteger())
	})

	t.Run("numeric duration keeps fractional seconds", func(t *testing.T) {
		variableMap := makeVariableMap(map[string]*core.Variable{
			"timeout": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_DURATION}}},
		})

		for _, tc := range []struct {
			seconds float64
			want    time.Duration
		}{
			{1.5, 1500 * time.Millisecond},
			{0.25, 250 * time.Millisecond},
			{-2.5, -2500 * time.Millisecond},
			{90, 90 * time.Second},
		} {
			values, err := structpb.NewStruct(map[string]any{"timeout": tc.seconds})
			require.NoError(t, err)

			literals, err := JSONValuesToLiterals(context.Background(), variableMap, values)
			require.NoError(t, err)
			require.Len(t, literals, 1)
			dur := literals[0].GetValue().GetScalar().GetPrimitive().GetDuration()
			require.NoError(t, dur.CheckValid())
			assert.Equal(t, tc.want, dur.AsDuration(), "seconds=%v", tc.seconds)
		}
	})
}

func createSimpleDataclassLiteralSingleType() ([]*task.NamedLiteral, *core.VariableMap) {
	structValue, _ := structpb.NewStruct(map[string]any{"field1": "value1"})
	literals := []*task.NamedLiteral{
		{
			Name: "test_struct",
			Value: &core.Literal{
				Value: &core.Literal_Scalar{
					Scalar: &core.Scalar{
						Value: &core.Scalar_Generic{
							Generic: structValue,
						},
					},
				},
			},
		},
	}

	metadata, _ := structpb.NewStruct(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"field1": map[string]any{
				"type": "string",
			},
		},
		"required": []any{"field1"},
	})
	variableMap := makeVariableMap(map[string]*core.Variable{
		"test_struct": {
			Type: &core.LiteralType{
				Type:     &core.LiteralType_Simple{Simple: core.SimpleType_STRUCT},
				Metadata: metadata,
			},
			Description: "A test struct",
		},
	})

	return literals, variableMap
}

func TestMsgpackBinaryLiteralToJson(t *testing.T) {
	// STRUCT is what the SDK uses for dicts it can't express as a LiteralMap
	// (non-string keys) as well as for dataclasses/pydantic models.
	structVariableMap := makeVariableMap(map[string]*core.Variable{
		"o0": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_STRUCT}}},
	})

	binaryLiteral := func(value []byte) []*task.NamedLiteral {
		return []*task.NamedLiteral{
			{Name: "o0", Value: &core.Literal{Value: &core.Literal_Scalar{Scalar: &core.Scalar{
				Value: &core.Scalar_Binary{Binary: &core.Binary{Value: value, Tag: "msgpack"}},
			}}}},
		}
	}

	defaultValue := func(t *testing.T, literals []*task.NamedLiteral) any {
		t.Helper()
		result, err := LiteralsToLaunchFormJson(context.Background(), literals, structVariableMap)
		require.NoError(t, err)
		properties := result.AsMap()["properties"].(map[string]any)
		return properties["o0"].(map[string]any)["default"]
	}

	t.Run("int-keyed map decodes instead of falling back to base64", func(t *testing.T) {
		// dict[int, int] returned by a real task; keys are stringified for JSON
		// and numbers land as float64 once through structpb.
		raw, err := base64.StdEncoding.DecodeString("hQNuBGMBcwVRAl8=")
		require.NoError(t, err)

		assert.Equal(t, map[string]any{
			"1": float64(115), "2": float64(95), "3": float64(110), "4": float64(99), "5": float64(81),
		}, defaultValue(t, binaryLiteral(raw)))
	})

	t.Run("string-keyed map still decodes", func(t *testing.T) {
		raw, err := msgpack.Marshal(map[string]any{"a": 1, "nested": map[string]any{"b": true}})
		require.NoError(t, err)

		assert.Equal(t, map[string]any{
			"a": float64(1), "nested": map[string]any{"b": true},
		}, defaultValue(t, binaryLiteral(raw)))
	})

	t.Run("non-msgpack bytes still fall back to base64", func(t *testing.T) {
		raw := []byte{0xc1, 0xc1, 0xc1}
		assert.Equal(t, base64.StdEncoding.EncodeToString(raw), defaultValue(t, binaryLiteral(raw)))
	})
}

func TestDatetimeLiteralKeepsSubSecondPrecision(t *testing.T) {
	ts := time.Date(2024, 5, 6, 7, 8, 9, 123456000, time.UTC)
	literals := []*task.NamedLiteral{
		{
			Name: "dt",
			Value: &core.Literal{Value: &core.Literal_Scalar{Scalar: &core.Scalar{Value: &core.Scalar_Primitive{
				Primitive: &core.Primitive{Value: &core.Primitive_Datetime{Datetime: timestamppb.New(ts)}},
			}}}},
		},
	}
	variableMap := makeVariableMap(map[string]*core.Variable{
		"dt": {Type: &core.LiteralType{Type: &core.LiteralType_Simple{Simple: core.SimpleType_DATETIME}}},
	})

	schema, err := LiteralsToLaunchFormJson(context.Background(), literals, variableMap)
	require.NoError(t, err)
	properties := schema.AsMap()["properties"].(map[string]any)
	assert.Equal(t, "2024-05-06T07:08:09.123456Z", properties["dt"].(map[string]any)["default"])

	roundTripped, err := LaunchFormJsonToLiterals(context.Background(), schema)
	require.NoError(t, err)
	require.Len(t, roundTripped, 1)
	assert.True(t, ts.Equal(roundTripped[0].GetValue().GetScalar().GetPrimitive().GetDatetime().AsTime()))
}
