package controller

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"

	flyteorgv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
)

func TestTruncateConditionMessage(t *testing.T) {
	t.Run("short message unchanged", func(t *testing.T) {
		assert.Equal(t, "boom", truncateConditionMessage("boom"))
	})

	t.Run("message at the limit unchanged", func(t *testing.T) {
		msg := strings.Repeat("a", maxConditionMessageBytes)
		assert.Equal(t, msg, truncateConditionMessage(msg))
	})

	t.Run("long message truncated", func(t *testing.T) {
		msg := strings.Repeat("a", maxConditionMessageBytes*2)
		got := truncateConditionMessage(msg)
		assert.LessOrEqual(t, len(got), maxConditionMessageBytes)
		assert.True(t, strings.HasSuffix(got, conditionMessageTruncationMarker))
		assert.True(t, strings.HasPrefix(got, "aaaa"))
	})

	t.Run("multi-byte rune straddling the boundary", func(t *testing.T) {
		cut := maxConditionMessageBytes - len(conditionMessageTruncationMarker)
		for pad := 0; pad < 4; pad++ {
			// "€" is 3 bytes; place it so that it crosses the cut point at each offset.
			msg := strings.Repeat("a", cut-pad) + strings.Repeat("€", 5000)
			got := truncateConditionMessage(msg)
			assert.LessOrEqual(t, len(got), maxConditionMessageBytes)
			assert.True(t, utf8.ValidString(got), "pad=%d", pad)
			assert.True(t, strings.HasSuffix(got, conditionMessageTruncationMarker))
		}
	})

	t.Run("4-byte rune straddling the boundary", func(t *testing.T) {
		cut := maxConditionMessageBytes - len(conditionMessageTruncationMarker)
		for pad := 1; pad < 4; pad++ {
			// U+1F600 is 4 bytes; place it so that the cut falls 1, 2 or 3 bytes into it.
			msg := strings.Repeat("a", cut-pad) + strings.Repeat("\U0001F600", 5000)
			got := truncateConditionMessage(msg)
			assert.LessOrEqual(t, len(got), maxConditionMessageBytes)
			assert.True(t, utf8.ValidString(got), "pad=%d", pad)
			assert.True(t, strings.HasSuffix(got, conditionMessageTruncationMarker))
			assert.NotContains(t, got, "\uFFFD")
		}
	})
}

func TestMapPhaseToConditionsTruncatesLongFailureMessage(t *testing.T) {
	ta := &flyteorgv1.TaskAction{}
	long := strings.Repeat("traceback line\n", 4000) // ~60 KiB
	mapPhaseToConditions(ta, pluginsCore.PhaseInfoFailure("UserError", long, nil))

	for _, ct := range []flyteorgv1.TaskActionConditionType{flyteorgv1.ConditionTypeProgressing, flyteorgv1.ConditionTypeFailed} {
		cond := meta.FindStatusCondition(ta.Status.Conditions, string(ct))
		require.NotNil(t, cond)
		assert.LessOrEqual(t, len(cond.Message), maxConditionMessageBytes)
		assert.True(t, utf8.ValidString(cond.Message))
		assert.True(t, strings.HasPrefix(cond.Message, "traceback line"))
		assert.True(t, strings.HasSuffix(cond.Message, conditionMessageTruncationMarker))
	}
}

func TestMapPhaseToConditionsTruncatesLongRetryableFailureMessage(t *testing.T) {
	ta := &flyteorgv1.TaskAction{}
	long := strings.Repeat("traceback line\n", 4000) // ~60 KiB
	mapPhaseToConditions(ta, pluginsCore.PhaseInfoRetryableFailure("UserError", long, nil))

	cond := meta.FindStatusCondition(ta.Status.Conditions, string(flyteorgv1.ConditionTypeProgressing))
	require.NotNil(t, cond)
	assert.LessOrEqual(t, len(cond.Message), maxConditionMessageBytes)
	assert.True(t, utf8.ValidString(cond.Message))
	assert.True(t, strings.HasPrefix(cond.Message, "traceback line"))
	assert.True(t, strings.HasSuffix(cond.Message, conditionMessageTruncationMarker))
}
