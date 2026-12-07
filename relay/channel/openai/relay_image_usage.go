package openai

import (
	"slices"
	"strconv"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// The permissive relay DTO intentionally defaults absent numbers to zero. The
// strict contract must instead prove each priced quantity from the wire.
type imageUsageFields map[string]ojson.Result

func imageFields(object ojson.Result, allowed ...string) imageUsageFields {
	if !object.IsObject() {
		return nil
	}
	fields := imageUsageFields{}
	object.ForEach(func(k, v ojson.Result) bool {
		key := k.String()
		if _, duplicate := fields[key]; duplicate || (len(allowed) > 0 && !slices.Contains(allowed, key)) {
			fields = nil
			return false
		}
		fields[key] = v
		return true
	})
	return fields
}

func (f imageUsageFields) count(key string) (int, bool) {
	value := f[key]
	if value.Type != ojson.Number {
		return 0, false
	}
	n, err := strconv.ParseUint(value.Raw, 10, 31)
	return int(n), err == nil
}

// Input totals require both modalities. For output only, one explicit modality
// and the known total prove the other; an omitted modality is never blindly zero.
func (f imageUsageFields) split(total int, derive bool) (text, image int, ok bool) {
	text, tOK := f.count("text_tokens")
	image, iOK := f.count("image_tokens")
	switch {
	case tOK && iOK:
		return text, image, text == total-image
	case derive && tOK && f["image_tokens"].Raw == "" && text <= total:
		return text, total - text, true
	case derive && iOK && f["text_tokens"].Raw == "" && image <= total:
		return total - image, image, true
	default:
		return 0, 0, false
	}
}

func strictOpenAIImageUsage(raw []byte, model string) (*dto.Usage, string) {
	envelope := imageFields(ojson.GetBytesNoCopy(raw, "@this"))
	if envelope == nil || (envelope["error"].Raw != "" && envelope["error"].Raw != "null") {
		return nil, "invalid_image_envelope"
	}
	if reported, exists := envelope["model"]; exists && (reported.Type != ojson.String || reported.String() != model) {
		// Only the published snapshots are equivalent; a date-like suffix is not evidence.
		const base, snapshot = "gpt-image-2", "gpt-image-2-2026-04-21"
		id := reported.String()
		sameFamily := model == base && id == snapshot || model == snapshot && id == base ||
			model == "gpt-image-1.5" && id == "gpt-image-1.5-2025-12-16"
		if reported.Type != ojson.String || !sameFamily {
			return nil, "upstream_image_model_mismatch"
		}
	}
	if envelope["usage"].Raw == "" {
		return nil, "missing_image_usage"
	}
	u := imageFields(envelope["usage"], "input_tokens", "output_tokens", "total_tokens", "input_tokens_details", "output_tokens_details")
	p, pOK := u.count("input_tokens")
	c, cOK := u.count("output_tokens")
	total, totalOK := u.count("total_tokens")
	if !pOK || !cOK || !totalOK || p != total-c {
		return nil, "invalid_image_token_totals"
	}
	in := imageFields(u["input_tokens_details"], "text_tokens", "image_tokens", "cached_tokens", "cached_tokens_details", "audio_tokens")
	text, img, ok := in.split(p, false)
	if !ok {
		return nil, "invalid_image_input_split"
	}
	if _, exists := in["audio_tokens"]; exists {
		if n, ok := in.count("audio_tokens"); !ok || n != 0 {
			return nil, "invalid_image_input_split"
		}
	}
	splitCacheAndOutput := model == "gpt-image-1.5"
	if !splitCacheAndOutput && model != "gpt-image-2" && model != "gpt-image-2-2026-04-21" {
		return nil, "unsupported_image_model"
	}
	input := dto.InputTokenDetails{TextTokens: text, ImageTokens: img}
	cache, hasCache := in.count("cached_tokens")
	if (in["cached_tokens"].Raw != "" && !hasCache) || cache > p {
		return nil, "invalid_image_cache_total"
	}
	if details, exists := in["cached_tokens_details"]; exists {
		d := imageFields(details, "text_tokens", "image_tokens", "audio_tokens")
		ct, tOK := d.count("text_tokens")
		ci, iOK := d.count("image_tokens")
		if a, exists := d["audio_tokens"]; exists && (a.Type != ojson.Number || a.Raw != "0") {
			return nil, "invalid_image_cache_split"
		}
		if !tOK || !iOK || ct > text || ci > img || (hasCache && ct != cache-ci) {
			return nil, "invalid_image_cache_split"
		}
		cache, hasCache = ct+ci, true
		input.CachedTokensDetails = &dto.CachedTokenDetails{TextTokens: &ct, ImageTokens: &ci}
	} else if splitCacheAndOutput && cache > 0 {
		return nil, "missing_image_cache_split"
	}
	if splitCacheAndOutput && !hasCache {
		return nil, "missing_image_cache_total"
	}
	input.CachedTokens = cache

	output := dto.OutputTokenDetails{ImageTokens: c}
	if details, exists := u["output_tokens_details"]; exists {
		d := imageFields(details, "text_tokens", "image_tokens", "audio_tokens", "reasoning_tokens")
		for _, key := range []string{"audio_tokens", "reasoning_tokens"} {
			if _, exists := d[key]; exists {
				if n, ok := d.count(key); !ok || n != 0 {
					return nil, "invalid_image_output_split"
				}
			}
		}
		text, img, ok := d.split(c, true)
		if !ok || (!splitCacheAndOutput && text != 0) {
			return nil, "invalid_image_output_split"
		}
		output = dto.OutputTokenDetails{TextTokens: text, ImageTokens: img}
	} else if splitCacheAndOutput && c != 0 {
		return nil, "missing_image_output_split"
	}
	return &dto.Usage{PromptTokens: p, InputTokens: p, CompletionTokens: c, OutputTokens: c, TotalTokens: total,
		PromptTokensDetails: input, InputTokensDetails: &input, CompletionTokenDetails: output, OutputTokensDetails: &output}, ""
}
