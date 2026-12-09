package service

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
)

func TestFoldRunStartTimeIntoHash(t *testing.T) {
	ts := timestamppb.New(time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC))
	ts2 := timestamppb.New(time.Date(2026, 6, 3, 13, 0, 0, 0, time.UTC))
	const h = "abc123"

	// No kickoff arg: the time isn't a declared input, so the hash is unchanged (caches across fires).
	assert.Equal(t, h, foldRunStartTimeIntoHash(h, "", ts, nil))
	// No run start time: unchanged.
	assert.Equal(t, h, foldRunStartTimeIntoHash(h, "start_time", nil, nil))
	// Kickoff arg + time: folded in (differs from the bare hash).
	folded := foldRunStartTimeIntoHash(h, "start_time", ts, nil)
	assert.NotEqual(t, h, folded)
	// Different fire times produce different hashes -> distinct cache keys per fire.
	assert.NotEqual(t, folded, foldRunStartTimeIntoHash(h, "start_time", ts2, nil))
	// Same (hash, arg, time) is stable -> a re-fire of the same scheduled time reuses the cache.
	assert.Equal(t, folded, foldRunStartTimeIntoHash(h, "start_time", ts, nil))
	// Kickoff arg in cache_ignore_input_vars: user excluded the trigger time from the cache key, so the
	// hash is unchanged across fires (cache hits, frozen timestamp) even though the time differs.
	assert.Equal(t, h, foldRunStartTimeIntoHash(h, "start_time", ts, []string{"start_time"}))
	assert.Equal(t, foldRunStartTimeIntoHash(h, "start_time", ts, []string{"start_time"}),
		foldRunStartTimeIntoHash(h, "start_time", ts2, []string{"start_time"}))
	// Cache-ignore list that doesn't include the kickoff arg: still folds.
	assert.NotEqual(t, h, foldRunStartTimeIntoHash(h, "start_time", ts, []string{"other"}))
}

func TestTruncateShortDescription_UnderLimit(t *testing.T) {
	desc := "Short description"
	result := truncateShortDescription(desc)
	assert.Equal(t, desc, result)
}

func TestTruncateShortDescription_AtLimit(t *testing.T) {
	desc := strings.Repeat("a", 255)
	result := truncateShortDescription(desc)
	assert.Equal(t, desc, result)
	assert.Len(t, result, 255)
}

func TestTruncateShortDescription_OverLimit(t *testing.T) {
	desc := strings.Repeat("a", 300)
	result := truncateShortDescription(desc)
	assert.Len(t, result, 255)
	assert.Equal(t, strings.Repeat("a", 255), result)
}

func TestTruncateLongDescription_UnderLimit(t *testing.T) {
	desc := "Long description"
	result := truncateLongDescription(desc)
	assert.Equal(t, desc, result)
}

func TestTruncateLongDescription_AtLimit(t *testing.T) {
	desc := strings.Repeat("b", 2048)
	result := truncateLongDescription(desc)
	assert.Equal(t, desc, result)
	assert.Len(t, result, 2048)
}

func TestTruncateLongDescription_OverLimit(t *testing.T) {
	desc := strings.Repeat("b", 3000)
	result := truncateLongDescription(desc)
	assert.Len(t, result, 2048)
	assert.Equal(t, strings.Repeat("b", 2048), result)
}

func TestTruncateDescription_UTF8Boundary(t *testing.T) {
	funcs := []struct {
		name  string
		fn    func(string) string
		limit int
	}{
		{"short", truncateShortDescription, 255},
		{"long", truncateLongDescription, 2048},
	}
	runes := []string{"é", "日", "😀"}
	for _, f := range funcs {
		for _, r := range runes {
			// Place the rune so it starts 0..len(r)-1 bytes before the limit, so it straddles it.
			for pad := f.limit - len(r) + 1; pad < f.limit; pad++ {
				desc := strings.Repeat("a", pad) + r + "tail"
				result := f.fn(desc)
				assert.True(t, utf8.ValidString(result), "%s %q pad=%d", f.name, r, pad)
				assert.LessOrEqual(t, len(result), f.limit)
				assert.Equal(t, strings.Repeat("a", pad), result)
			}
			// Rune ending exactly at the limit is kept.
			pad := f.limit - len(r)
			desc := strings.Repeat("a", pad) + r + "tail"
			assert.Equal(t, strings.Repeat("a", pad)+r, f.fn(desc))
		}
	}
}

func TestFillDefaultInputs(t *testing.T) {
	t.Run("nil inputs gets defaults", func(t *testing.T) {
		defaults := []*task.NamedParameter{
			{
				Name: "x",
				Parameter: &core.Parameter{
					Behavior: &core.Parameter_Default{Default: newStringLiteral("default_val")},
				},
			},
		}
		result := fillDefaultInputs(nil, defaults)
		require.Len(t, result.Literals, 1)
		assert.Equal(t, "x", result.Literals[0].Name)
	})

	t.Run("existing input not overridden by default", func(t *testing.T) {
		inputs := &task.Inputs{
			Literals: []*task.NamedLiteral{
				{Name: "x", Value: newStringLiteral("user_val")},
			},
		}
		defaults := []*task.NamedParameter{
			{
				Name: "x",
				Parameter: &core.Parameter{
					Behavior: &core.Parameter_Default{Default: newStringLiteral("default_val")},
				},
			},
		}
		result := fillDefaultInputs(inputs, defaults)
		require.Len(t, result.Literals, 1)
		assert.Equal(t, "x", result.Literals[0].Name)
		// Should keep the user-provided value
		assert.Equal(t, "user_val", result.Literals[0].Value.GetScalar().GetPrimitive().GetStringValue())
	})

	t.Run("missing input filled with default", func(t *testing.T) {
		inputs := &task.Inputs{
			Literals: []*task.NamedLiteral{
				{Name: "x", Value: newStringLiteral("user_val")},
			},
		}
		defaults := []*task.NamedParameter{
			{
				Name: "y",
				Parameter: &core.Parameter{
					Behavior: &core.Parameter_Default{Default: newIntLiteral(42)},
				},
			},
		}
		result := fillDefaultInputs(inputs, defaults)
		require.Len(t, result.Literals, 2)
		assert.Equal(t, "x", result.Literals[0].Name)
		assert.Equal(t, "y", result.Literals[1].Name)
	})

	t.Run("default without value is skipped", func(t *testing.T) {
		inputs := &task.Inputs{}
		defaults := []*task.NamedParameter{
			{
				Name:      "z",
				Parameter: &core.Parameter{},
			},
		}
		result := fillDefaultInputs(inputs, defaults)
		assert.Empty(t, result.Literals)
	})

	t.Run("nil defaults returns inputs unchanged", func(t *testing.T) {
		inputs := &task.Inputs{
			Literals: []*task.NamedLiteral{
				{Name: "a", Value: newStringLiteral("val")},
			},
		}
		result := fillDefaultInputs(inputs, nil)
		require.Len(t, result.Literals, 1)
		assert.Equal(t, "a", result.Literals[0].Name)
	})
}

func TestTaskIdFromTaskSpec(t *testing.T) {
	t.Run("nil spec returns nil", func(t *testing.T) {
		assert.Nil(t, taskIdFromTaskSpec(nil))
	})

	t.Run("extracts id from task spec", func(t *testing.T) {
		spec := &task.TaskSpec{
			TaskTemplate: &core.TaskTemplate{
				Id: &core.Identifier{
					Org:     "org1",
					Project: "proj1",
					Domain:  "dev",
					Name:    "my-task",
					Version: "v1",
				},
			},
		}
		id := taskIdFromTaskSpec(spec)
		assert.Equal(t, "", id.Org)
		assert.Equal(t, "proj1", id.Project)
		assert.Equal(t, "dev", id.Domain)
		assert.Equal(t, "my-task", id.Name)
		assert.Equal(t, "v1", id.Version)
	})

	t.Run("spec without template returns empty id", func(t *testing.T) {
		spec := &task.TaskSpec{}
		id := taskIdFromTaskSpec(spec)
		assert.NotNil(t, id)
		assert.Empty(t, id.Name)
	})
}

func TestGenerateCacheKeyForTask(t *testing.T) {
	t.Run("deterministic output", func(t *testing.T) {
		tmpl := &core.TaskTemplate{
			Id:   &core.Identifier{Name: "my-task"},
			Type: "python",
			Metadata: &core.TaskMetadata{
				Discoverable:     true,
				DiscoveryVersion: "1.0",
			},
			Interface: &core.TypedInterface{},
		}
		inputs := &task.Inputs{
			Literals: []*task.NamedLiteral{
				{Name: "x", Value: newStringLiteral("hello")},
			},
		}

		hash1, err := computeFilteredInputsHash(tmpl, inputs)
		require.NoError(t, err)
		key1, err := generateCacheKeyForTask(tmpl, hash1)
		require.NoError(t, err)
		assert.NotEmpty(t, key1)

		hash2, err := computeFilteredInputsHash(tmpl, inputs)
		require.NoError(t, err)
		key2, err := generateCacheKeyForTask(tmpl, hash2)
		require.NoError(t, err)
		assert.Equal(t, key1, key2)
	})

	t.Run("different inputs produce different keys", func(t *testing.T) {
		tmpl := &core.TaskTemplate{
			Id:   &core.Identifier{Name: "my-task"},
			Type: "python",
			Metadata: &core.TaskMetadata{
				Discoverable:     true,
				DiscoveryVersion: "1.0",
			},
		}

		hash1, err := computeFilteredInputsHash(tmpl, &task.Inputs{
			Literals: []*task.NamedLiteral{
				{Name: "x", Value: newStringLiteral("hello")},
			},
		})
		require.NoError(t, err)
		key1, err := generateCacheKeyForTask(tmpl, hash1)
		require.NoError(t, err)

		hash2, err := computeFilteredInputsHash(tmpl, &task.Inputs{
			Literals: []*task.NamedLiteral{
				{Name: "x", Value: newStringLiteral("world")},
			},
		})
		require.NoError(t, err)
		key2, err := generateCacheKeyForTask(tmpl, hash2)
		require.NoError(t, err)

		assert.NotEqual(t, key1, key2)
	})

	t.Run("ignored input vars are excluded", func(t *testing.T) {
		tmpl := &core.TaskTemplate{
			Id:   &core.Identifier{Name: "my-task"},
			Type: "python",
			Metadata: &core.TaskMetadata{
				Discoverable:         true,
				DiscoveryVersion:     "1.0",
				CacheIgnoreInputVars: []string{"y"},
			},
		}
		inputs := &task.Inputs{
			Literals: []*task.NamedLiteral{
				{Name: "x", Value: newStringLiteral("hello")},
				{Name: "y", Value: newStringLiteral("ignored")},
			},
		}

		hashWithIgnored, err := computeFilteredInputsHash(tmpl, inputs)
		require.NoError(t, err)
		keyWithIgnored, err := generateCacheKeyForTask(tmpl, hashWithIgnored)
		require.NoError(t, err)

		// Same template without the ignored var should produce same key
		inputsWithoutY := &task.Inputs{
			Literals: []*task.NamedLiteral{
				{Name: "x", Value: newStringLiteral("hello")},
			},
		}
		hashWithout, err := computeFilteredInputsHash(tmpl, inputsWithoutY)
		require.NoError(t, err)
		keyWithout, err := generateCacheKeyForTask(tmpl, hashWithout)
		require.NoError(t, err)

		assert.Equal(t, keyWithIgnored, keyWithout)
	})

	t.Run("nil inputs", func(t *testing.T) {
		tmpl := &core.TaskTemplate{
			Id:   &core.Identifier{Name: "my-task"},
			Type: "python",
			Metadata: &core.TaskMetadata{
				Discoverable:     true,
				DiscoveryVersion: "1.0",
			},
		}
		hash, err := computeFilteredInputsHash(tmpl, nil)
		require.NoError(t, err)
		key, err := generateCacheKeyForTask(tmpl, hash)
		require.NoError(t, err)
		assert.NotEmpty(t, key)
	})
}

func TestValidatePodTemplateName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"empty means no template", "", false},
		{"plain name", "gpu-template", false},
		{"dotted subdomain", "team.gpu-template", false},
		{"uppercase and space", "GPU Template", true},
		{"leading hyphen", "-gpu", true},
		{"at the 253 cap", strings.Repeat("a", 253), false},
		{"over the 253 cap", strings.Repeat("a", 254), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePodTemplateName(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
				return
			}
			assert.NoError(t, err)
		})
	}
}
