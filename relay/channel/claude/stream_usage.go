package claude

import (
	"math"
	"strconv"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

const (
	inCount = iota
	outCount
	cacheRead
	cacheWrite
	cache5m
	cache1h
	thinking
	numClaudeCounts
)

var claudeCountFields = [numClaudeCounts]string{
	"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens",
	"cache_creation.ephemeral_5m_input_tokens", "cache_creation.ephemeral_1h_input_tokens", "output_tokens_details.thinking_tokens",
}

var claudeToolFields = [...]string{"web_search_requests", "web_fetch_requests", "code_execution_requests", "tool_search_requests"}

var flatCacheFields = [2]string{"claude_cache_creation_5_m_tokens", "claude_cache_creation_1_h_tokens"}

// -1 denotes an omitted field. Unlike an int DTO this retains an explicit zero.
func claudeStreamCounts(object ojson.Result) (counts [numClaudeCounts]int, ok bool) {
	for i, field := range claudeCountFields {
		counts[i] = -1
		value := object.Get(field)
		if !value.Exists() {
			continue
		}
		n, err := strconv.ParseUint(value.Raw, 10, 31)
		if value.Type != ojson.Number || err != nil {
			return counts, false
		}
		counts[i] = int(n)
	}
	for i, field := range flatCacheFields {
		if v := object.Get(field); v.Exists() {
			n, err := strconv.ParseUint(v.Raw, 10, 31)
			part := &counts[cache5m+i]
			if v.Type != ojson.Number || err != nil || (*part >= 0 && int(n) > 0 && *part != int(n)) {
				return counts, false
			}
			if *part < 0 {
				*part = int(n)
			}
		}
	}
	return counts, true
}

// applyNativeClaudeStreamUsage takes only the provider frame and the previously
// verified snapshot. Never seed it from the request, content text or local estimates.
func applyNativeClaudeStreamUsage(data string, path string, wire *dto.ClaudeUsage, previous *dto.Usage) (string, *dto.Usage, bool, error) {
	if previous == nil || previous.ClaudeStreamUsageSource == "" {
		previous = &dto.Usage{UsageSemantic: dto.BillingUsageSemanticAnthropic, ClaudeStreamUsageSource: dto.ClaudeStreamUsageUnverified}
	}
	raw := ojson.Get(data, path)
	outer, valid := claudeStreamCounts(raw)
	counts := outer
	source := "standard"
	side := raw.Get("billing_usage")
	if side.Exists() {
		source = "billing_usage"
		var b *dto.BillingUsage
		if wire != nil {
			b = wire.BillingUsage
		}
		// A display value next to an estimated/incompatible sidecar is not
		// independent evidence; reject the whole frame, not just the sidecar.
		estimated := side.Get("estimated")
		valid = valid && (!estimated.Exists() || estimated.Raw == "false") && b != nil && !b.Estimated &&
			b.ClaudeUsage != nil && b.ClaudeUsage.BillingUsage == nil &&
			b.OpenAIUsage == nil && b.GeminiUsageMetadata == nil &&
			(b.Source == dto.BillingUsageSourceClaudeMessages || b.Semantic == dto.BillingUsageSemanticAnthropic) &&
			(b.Source == "" || b.Source == dto.BillingUsageSourceClaudeMessages) &&
			(b.Semantic == "" || b.Semantic == dto.BillingUsageSemanticAnthropic)
		inner, ok := claudeStreamCounts(side.Get("claude_usage"))
		hasInner := false
		for i, n := range inner {
			if n < 0 {
				if outer[i] > 0 {
					source = "mixed"
				}
				continue
			}
			hasInner = true
			if outer[i] > 0 && outer[i] != n {
				valid = false
			}
			counts[i] = n
		}
		valid = valid && ok && hasInner
	}
	values := [numClaudeCounts]int{previous.PromptTokens, previous.CompletionTokens, previous.PromptTokensDetails.CachedTokens,
		previous.PromptTokensDetails.CachedCreationTokens, previous.ClaudeCacheCreation5mTokens, previous.ClaudeCacheCreation1hTokens,
		previous.CompletionTokenDetails.ReasoningTokens}
	before := values
	hasCounts := false
	for i, n := range counts {
		if n < 0 {
			continue
		}
		hasCounts = true
		// Delta frames can repeat zero placeholders for already reported input
		// and cache counts; only output and its breakdown can correct to zero.
		if !(path == "usage" && n == 0 && i != outCount && i != thinking) {
			values[i] = n
		}
	}
	split := int64(values[cache5m]) + int64(values[cache1h])
	if counts[cacheWrite] < 0 && split > int64(values[cacheWrite]) && split <= math.MaxInt32 {
		values[cacheWrite] = int(split)
	}
	total := int64(values[inCount]) + int64(values[outCount]) + int64(values[cacheRead]) + int64(values[cacheWrite])
	// Tools have their own tariff. A tool-only delta may carry real counters,
	// but it must not turn a missing token receipt into a billable snapshot.
	hasTools := false
	for _, object := range []ojson.Result{raw, side.Get("claude_usage")} {
		tools := object.Get("server_tool_use")
		if !tools.Exists() || tools.Raw == "null" {
			continue
		}
		valid = valid && tools.IsObject()
		for _, field := range claudeToolFields {
			if value := tools.Get(field); value.Exists() {
				_, err := strconv.ParseUint(value.Raw, 10, 31)
				valid = valid && value.Type == ojson.Number && err == nil
				hasTools = true
			}
		}
	}
	frameAccepted := valid && !hasCounts && !side.Exists() && hasTools
	valid = valid && hasCounts && total <= math.MaxInt32 && split <= int64(values[cacheWrite]) &&
		(counts[thinking] < 0 || values[thinking] <= values[outCount])
	next := previous
	if valid {
		values[thinking] = min(values[thinking], values[outCount])
		cu := &dto.ClaudeUsage{
			InputTokens: values[inCount], OutputTokens: values[outCount], CacheReadInputTokens: values[cacheRead],
			CacheCreationInputTokens: values[cacheWrite],
		}
		if values[cache5m] != 0 || values[cache1h] != 0 {
			cu.CacheCreation = &dto.ClaudeCacheCreationUsage{Ephemeral5mInputTokens: values[cache5m], Ephemeral1hInputTokens: values[cache1h]}
		}
		if values[thinking] != 0 {
			cu.OutputTokensDetails = &dto.ClaudeOutputTokensDetails{ThinkingTokens: values[thinking]}
		}
		if total == 0 {
			source = dto.ClaudeStreamUsageUnverified
		} else if previous.ClaudeStreamUsageSource != dto.ClaudeStreamUsageUnverified && previous.ClaudeStreamUsageSource != source {
			source = "mixed"
		}
		next = &dto.Usage{
			PromptTokens: cu.InputTokens, CompletionTokens: cu.OutputTokens, TotalTokens: cu.InputTokens + cu.OutputTokens,
			InputTokens: int(total) - cu.OutputTokens, OutputTokens: cu.OutputTokens, UsageSemantic: dto.BillingUsageSemanticAnthropic,
			PromptTokensDetails:         dto.InputTokenDetails{CachedTokens: cu.CacheReadInputTokens, CachedCreationTokens: cu.CacheCreationInputTokens},
			CompletionTokenDetails:      dto.OutputTokenDetails{ReasoningTokens: values[thinking]},
			ClaudeCacheCreation5mTokens: values[cache5m], ClaudeCacheCreation1hTokens: values[cache1h],
			BillingUsage: dto.NewClaudeMessagesBillingUsage(cu), ClaudeStreamUsageSource: source,
		}
	} else {
		values = before
	}
	// Patch only known keys: remarshal of the Claude DTO would drop vendor
	// metadata and unknown fields inside cache_creation and usage itself.
	var err error
	paths := []string{path}
	if side.Exists() {
		if valid || side.Get("claude_usage").IsObject() {
			paths = append(paths, path+".billing_usage.claude_usage")
		}
		if !valid {
			// Keep vendor metadata inside a rejected Claude sidecar. Remove
			// billable dialects and identity, so other gateways cannot bill it.
			for _, key := range []string{"source", "semantic", "openai_usage", "gemini_usage_metadata", "claude_usage.billing_usage"} {
				if side.Get(key).Exists() {
					if data, err = ojson.Delete(data, path+".billing_usage."+key); err != nil {
						return "", previous, false, err
					}
				}
			}
		}
	}
	frameAccepted = valid || frameAccepted
	for _, prefix := range paths {
		if !frameAccepted {
			for _, field := range claudeToolFields {
				key := prefix + ".server_tool_use." + field
				if ojson.Get(data, key).Exists() {
					if data, err = ojson.Delete(data, key); err != nil {
						return "", previous, false, err
					}
				}
			}
		}
		for i := range numClaudeCounts + len(flatCacheFields) {
			idx := i
			var field string
			if i < numClaudeCounts {
				field = claudeCountFields[i]
			} else {
				idx = cache5m + i - numClaudeCounts
				field = flatCacheFields[i-numClaudeCounts]
			}
			key := prefix + "." + field
			v := ojson.Get(data, key)
			// An invalid frame is not evidence of a zero usage.
			if !valid && (next.ClaudeStreamUsageSource == dto.ClaudeStreamUsageUnverified || prefix != path) {
				if v.Exists() {
					data, err = ojson.Delete(data, key)
				}
			} else if v.Exists() || (i < numClaudeCounts && (values[idx] != 0 || valid && counts[idx] == 0 && idx <= outCount)) {
				if v.Raw != strconv.Itoa(values[idx]) {
					data, err = ojson.Set(data, key, values[idx])
				}
			}
			if err != nil {
				return "", previous, false, err
			}
		}
	}
	return data, next, frameAccepted, nil
}
