package common

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const chatToolsEffortBody = `{"model":"gpt-6-luna","reasoning_effort":"medium","messages":[{"role":"user","content":"list files"}],"tools":[{"type":"function","function":{"name":"ls","parameters":{"type":"object"}}}],"tool_choice":"auto"}`

const chatToolsNoEffortBody = `{"model":"gpt-6-luna","messages":[{"role":"user","content":"list files"}],"tools":[{"type":"function","function":{"name":"ls","parameters":{"type":"object"}}}]}`

func TestResolveToolsReasoningConflictDefaultSetsNone(t *testing.T) {
	out, result, err := ResolveToolsReasoningConflict([]byte(chatToolsEffortBody), dto.ChannelOtherSettings{}, "gpt-6-luna")
	require.NoError(t, err)
	require.True(t, result.Changed)
	assert.Equal(t, dto.ToolsReasoningConflictSetNone, result.Policy)
	assert.Equal(t, "none", result.Effort)

	assert.Equal(t, "none", ojson.GetBytes(out, "reasoning_effort").String(), "the effort must become an explicit none")
	assert.True(t, ojson.GetBytes(out, "tools").IsArray(), "tools must survive: the client asked for a function call")
	// A single-member in-place replacement keeps every other byte and the order.
	assert.Equal(t, strings.Replace(chatToolsEffortBody, `"reasoning_effort":"medium"`, `"reasoning_effort":"none"`, 1), string(out))
}

// #29: the upstream treats a missing reasoning_effort as the model default, so
// a request that never carried the member hits the same 400. The fix has to
// cover that shape too, not only the one where the client sent an effort.
func TestResolveToolsReasoningConflictFillsMissingEffort(t *testing.T) {
	out, result, err := ResolveToolsReasoningConflict([]byte(chatToolsNoEffortBody), dto.ChannelOtherSettings{}, "gpt-6-luna")
	require.NoError(t, err)
	require.True(t, result.Changed, "a body with tools and no effort still conflicts upstream")
	assert.Equal(t, dto.ToolsReasoningConflictSetNone, result.Policy)
	assert.Equal(t, "none", ojson.GetBytes(out, "reasoning_effort").String())
	assert.True(t, ojson.GetBytes(out, "tools").IsArray())
}

func TestResolveToolsReasoningConflictNoneIsNoOp(t *testing.T) {
	body := strings.Replace(chatToolsEffortBody, `"reasoning_effort":"medium"`, `"reasoning_effort":"none"`, 1)
	out, result, err := ResolveToolsReasoningConflict([]byte(body), dto.ChannelOtherSettings{}, "gpt-6-luna")
	require.NoError(t, err)
	assert.False(t, result.Changed, "an explicit none is already legal")
	assert.Equal(t, "none", result.Effort)
	assert.Equal(t, body, string(out))
}

// The legacy policy is kept for channels that saved it explicitly, but it must
// not be the default: dropping the member leaves the upstream default effort in
// place, which is exactly the bug #29 reported.
func TestResolveToolsReasoningConflictLegacyStripEffort(t *testing.T) {
	settings := dto.ChannelOtherSettings{ToolsReasoningConflictPolicy: dto.ToolsReasoningConflictStripEffort}
	out, result, err := ResolveToolsReasoningConflict([]byte(chatToolsEffortBody), settings, "gpt-6-luna")
	require.NoError(t, err)
	require.True(t, result.Changed)
	assert.False(t, ojson.GetBytes(out, "reasoning_effort").Exists())
	assert.True(t, ojson.GetBytes(out, "tools").IsArray())
	assert.Empty(t, result.Effort)
}

func TestResolveToolsReasoningConflictStripTools(t *testing.T) {
	settings := dto.ChannelOtherSettings{ToolsReasoningConflictPolicy: dto.ToolsReasoningConflictStripTools}
	out, result, err := ResolveToolsReasoningConflict([]byte(chatToolsEffortBody), settings, "gpt-6-luna")
	require.NoError(t, err)
	require.True(t, result.Changed)

	for _, member := range []string{"tools", "tool_choice"} {
		assert.False(t, ojson.GetBytes(out, member).Exists(), "%s must be gone", member)
	}
	assert.Equal(t, "medium", ojson.GetBytes(out, "reasoning_effort").String())
	assert.Equal(t, "medium", result.Effort)
}

func TestResolveToolsReasoningConflictPassthrough(t *testing.T) {
	settings := dto.ChannelOtherSettings{ToolsReasoningConflictPolicy: dto.ToolsReasoningConflictPassthrough}
	out, result, err := ResolveToolsReasoningConflict([]byte(chatToolsEffortBody), settings, "gpt-6-luna")
	require.NoError(t, err)
	assert.False(t, result.Changed)
	assert.Equal(t, chatToolsEffortBody, string(out))
}

func TestResolveToolsReasoningConflictLeavesLegalCombinations(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		model string
	}{
		{
			name:  "no tools",
			body:  `{"model":"gpt-6-luna","reasoning_effort":"medium","messages":[{"role":"user","content":"x"}]}`,
			model: "gpt-6-luna",
		},
		{
			name:  "empty tools array",
			body:  `{"model":"gpt-6-luna","reasoning_effort":"medium","messages":[{"role":"user","content":"x"}],"tools":[]}`,
			model: "gpt-6-luna",
		},
		{
			name:  "non reasoning model keeps both",
			body:  `{"model":"gpt-5.2","reasoning_effort":"medium","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"ls"}}]}`,
			model: "gpt-5.2",
		},
		{
			name:  "legacy reasoning model without the restriction",
			body:  `{"model":"o3","reasoning_effort":"medium","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"ls"}}]}`,
			model: "o3",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, result, err := ResolveToolsReasoningConflict([]byte(tc.body), dto.ChannelOtherSettings{}, tc.model)
			require.NoError(t, err)
			assert.False(t, result.Changed)
			assert.Equal(t, tc.body, string(out))
		})
	}
}

func TestResolveToolsReasoningConflictGpt6Family(t *testing.T) {
	for _, model := range []string{
		"gpt-6-luna", "gpt-6-luna-2026-01-15", "gpt-6-sol", "gpt-6-astra",
		"gpt-6.1-sol", "gpt-6.1-terra", "GPT-6-LUNA",
	} {
		t.Run(model, func(t *testing.T) {
			assert.True(t, IsReasoningModelForToolsConflict(model))
			_, result, err := ResolveToolsReasoningConflict([]byte(chatToolsEffortBody), dto.ChannelOtherSettings{}, model)
			require.NoError(t, err)
			assert.True(t, result.Changed)
		})
	}
	for _, model := range []string{"gpt-5.2", "gpt-4.1", "o3", "deepseek-v4-pro", ""} {
		assert.False(t, IsReasoningModelForToolsConflict(model), model)
	}
}

func TestResolveToolsReasoningConflictKeepsUnknownBytes(t *testing.T) {
	body := `{"model":"gpt-6-luna","reasoning_effort":"high","seed":7,"x_custom":{"a":[1,2]},"messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"ls"}}],"stream":true}`
	out, result, err := ResolveToolsReasoningConflict([]byte(body), dto.ChannelOtherSettings{}, "gpt-6-luna")
	require.NoError(t, err)
	require.True(t, result.Changed)
	assert.Equal(t, "none", ojson.GetBytes(out, "reasoning_effort").String())
	assert.Equal(t, float64(7), ojson.GetBytes(out, "seed").Float())
	assert.Equal(t, `{"a":[1,2]}`, ojson.GetBytes(out, "x_custom").String())
	assert.True(t, ojson.GetBytes(out, "stream").Bool())
	// Member order is preserved: reasoning_effort stays where it was.
	assert.True(t, strings.Index(string(out), `"reasoning_effort"`) < strings.Index(string(out), `"seed"`), string(out))
}

func TestInvalidToolsReasoningConflictPolicy(t *testing.T) {
	require.NoError(t, (*dto.ChannelOtherSettings)(nil).ValidateToolsReasoningConflictPolicy())
	require.NoError(t, (&dto.ChannelOtherSettings{}).ValidateToolsReasoningConflictPolicy())
	require.NoError(t, (&dto.ChannelOtherSettings{ToolsReasoningConflictPolicy: "PASSTHROUGH"}).ValidateToolsReasoningConflictPolicy())
	err := (&dto.ChannelOtherSettings{ToolsReasoningConflictPolicy: "drop_everything"}).ValidateToolsReasoningConflictPolicy()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tools_reasoning_conflict_policy")

	// An unknown stored value must not silently disable the fix.
	assert.Equal(t, dto.ToolsReasoningConflictSetNone,
		(&dto.ChannelOtherSettings{ToolsReasoningConflictPolicy: "bogus"}).ToolsReasoningConflictPolicyOrDefault())
}
