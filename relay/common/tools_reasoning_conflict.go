package common

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// IsReasoningModelForToolsConflict reports whether a model rejects function
// tools combined with a non-none reasoning effort on /v1/chat/completions.
// OpenAI enforces that rule on the gpt-6 family (gpt-6, gpt-6-sol, gpt-6-luna,
// gpt-6-astra, gpt-6.1-sol, gpt-6.1-terra and date snapshots of each): a
// reasoning turn does not emit tool_calls, so the two are mutually exclusive on
// the chat surface. The o-series still accepts tools with an effort, so it is
// deliberately not included; a channel that sees the same rejection for another
// family sets tools_reasoning_conflict_policy explicitly.
func IsReasoningModelForToolsConflict(modelName string) bool {
	name := strings.ToLower(strings.TrimSpace(modelName))
	if name == "" {
		return false
	}
	return strings.HasPrefix(name, "gpt-6")
}

// toolsReasoningConflictResult describes what a resolution pass changed.
type ToolsReasoningConflictResult struct {
	// Changed reports whether the outbound body differs from the input.
	Changed bool
	// Policy is the effective policy that was applied.
	Policy string
	// Effort is the reasoning_effort the outbound body now carries. Empty means
	// the member is absent. Callers set it on RelayInfo so logging and billing
	// see the same value the upstream receives.
	Effort string
}

// ResolveToolsReasoningConflict rewrites a chat/completions body that carries
// function tools for a reasoning model the upstream refuses to combine with
// reasoning.
//
// The upstream rejects tools plus a non-none reasoning_effort with a hard 400,
// and treats a *missing* reasoning_effort as the model default rather than as
// "off" - so deleting the member is not a fix. The default policy writes an
// explicit "none", which is the only value that clears the reasoning mode.
//
// Only the members that change are touched, so the client's key order and all
// other bytes survive. A body without the conflict is returned unchanged and
// Changed is false, which keeps the call site cheap for the common case.
func ResolveToolsReasoningConflict(jsonData []byte, settings dto.ChannelOtherSettings, modelNames ...string) ([]byte, ToolsReasoningConflictResult, error) {
	policy := settings.ToolsReasoningConflictPolicyOrDefault()
	if policy == dto.ToolsReasoningConflictPassthrough {
		return jsonData, ToolsReasoningConflictResult{Policy: policy}, nil
	}
	if !ojson.ValidBytes(jsonData) {
		return jsonData, ToolsReasoningConflictResult{Policy: policy}, nil
	}

	tools := ojson.GetBytes(jsonData, "tools")
	if !tools.Exists() || !tools.IsArray() || len(tools.Array()) == 0 {
		return jsonData, ToolsReasoningConflictResult{Policy: policy, Effort: currentEffort(jsonData)}, nil
	}

	matched := false
	for _, modelName := range modelNames {
		if IsReasoningModelForToolsConflict(modelName) {
			matched = true
			break
		}
	}
	if !matched {
		return jsonData, ToolsReasoningConflictResult{Policy: policy, Effort: currentEffort(jsonData)}, nil
	}

	doc := ojson.NewDoc(jsonData)
	switch policy {
	case dto.ToolsReasoningConflictStripTools:
		if err := DeleteJSONMember(doc, "tools"); err != nil {
			return nil, ToolsReasoningConflictResult{}, err
		}
		// tool_choice without tools is rejected by every OpenAI-compatible
		// upstream, so it goes with them.
		if err := DeleteJSONMember(doc, "tool_choice"); err != nil {
			return nil, ToolsReasoningConflictResult{}, err
		}
		if err := DeleteJSONMember(doc, "parallel_tool_calls"); err != nil {
			return nil, ToolsReasoningConflictResult{}, err
		}
		return doc.Bytes(), ToolsReasoningConflictResult{Changed: true, Policy: policy, Effort: currentEffort(jsonData)}, nil
	case dto.ToolsReasoningConflictStripEffort:
		// Legacy. Dropping the member leaves the upstream default effort in
		// place, so this only helps an upstream that really means "absent = off".
		if !hasReasoningEffort(jsonData) {
			return jsonData, ToolsReasoningConflictResult{Policy: policy}, nil
		}
		if err := DeleteJSONMember(doc, "reasoning_effort"); err != nil {
			return nil, ToolsReasoningConflictResult{}, err
		}
		return doc.Bytes(), ToolsReasoningConflictResult{Changed: true, Policy: policy}, nil
	default:
		// Already "none": the request is legal, leave the bytes alone.
		if isNoneEffort(jsonData) {
			return jsonData, ToolsReasoningConflictResult{Policy: policy, Effort: "none"}, nil
		}
		if err := SetJSONMember(doc, "", "reasoning_effort", "none"); err != nil {
			return nil, ToolsReasoningConflictResult{}, err
		}
		return doc.Bytes(), ToolsReasoningConflictResult{Changed: true, Policy: policy, Effort: "none"}, nil
	}
}

// hasReasoningEffort reports whether the body carries a reasoning_effort member,
// whatever its value.
func hasReasoningEffort(jsonData []byte) bool {
	return ojson.GetBytes(jsonData, "reasoning_effort").Exists()
}

// isNoneEffort reports whether the body explicitly disables reasoning.
func isNoneEffort(jsonData []byte) bool {
	effort := ojson.GetBytes(jsonData, "reasoning_effort")
	if !effort.Exists() {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(effort.String()), "none")
}

// currentEffort returns the normalized reasoning_effort the body carries.
func currentEffort(jsonData []byte) string {
	effort := ojson.GetBytes(jsonData, "reasoning_effort")
	if !effort.Exists() {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(effort.String()))
}
