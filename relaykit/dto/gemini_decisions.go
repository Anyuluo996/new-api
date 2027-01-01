package dto

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// GeminiDecisionsMaxQuestions is the upstream Decisions API limit on the
// number of questions per request.
const GeminiDecisionsMaxQuestions = 1000

// GeminiDecisionsRequest is the native Decisions protocol body. Input and
// questions keep their raw JSON so every documented shape (string input,
// content blocks, block arrays, per-question criteria variants) reaches the
// upstream unchanged; only the fields the gateway must understand for
// routing and billing are typed. Deeper question semantics (instructions and
// criteria shapes) are the upstream's contract to validate.
type GeminiDecisionsRequest struct {
	Model     string                     `json:"model"`
	Input     json.RawMessage            `json:"input,omitempty"`
	Questions map[string]json.RawMessage `json:"questions"`
}

// Validate checks the fields the gateway relies on: model for channel
// selection, input presence, and the question map shape with a known type
// per entry.
func (r *GeminiDecisionsRequest) Validate() error {
	if r.Model == "" {
		return errors.New("model is required")
	}
	if len(r.Input) == 0 || kitutil.GetJsonType(r.Input) == "null" {
		return errors.New("input is required")
	}
	if len(r.Questions) == 0 {
		return errors.New("questions is required")
	}
	if len(r.Questions) > GeminiDecisionsMaxQuestions {
		return fmt.Errorf("questions supports at most %d entries per request", GeminiDecisionsMaxQuestions)
	}
	for id, raw := range r.Questions {
		if kitutil.GetJsonType(raw) != "object" {
			return fmt.Errorf("questions[%s] must be an object", id)
		}
		var question struct {
			Type string `json:"type"`
		}
		if err := kitutil.Unmarshal(raw, &question); err != nil {
			return fmt.Errorf("questions[%s] is not a valid question object", id)
		}
		switch question.Type {
		case "noul", "choice", "score":
		default:
			return fmt.Errorf("questions[%s].type must be noul, choice, or score", id)
		}
	}
	return nil
}

func (r *GeminiDecisionsRequest) GetTokenCountMeta() *types.TokenCountMeta {
	var inputTexts []string
	var files []*types.FileMeta

	// Shared input: a plain string or an array of content blocks. Parsing is
	// best effort — a shape that does not match falls back to counting the
	// raw JSON so the estimate errs on the high side, never silently to zero.
	var input any
	if kitutil.Unmarshal(r.Input, &input) == nil {
		collectDecisionsContent(input, &inputTexts, &files)
	} else {
		inputTexts = append(inputTexts, string(r.Input))
	}
	for _, raw := range r.Questions {
		collectDecisionsQuestionText(raw, &inputTexts)
	}

	return &types.TokenCountMeta{
		TokenType:   types.TokenTypeTokenizer,
		CombineText: strings.Join(inputTexts, "\n"),
		Files:       files,
	}
}

// IsStream returns false because the Decisions protocol has no streaming mode.
func (r *GeminiDecisionsRequest) IsStream(_ *http.Request) bool { return false }

// SetModelName updates the request model for upstream channel model mapping.
func (r *GeminiDecisionsRequest) SetModelName(model string) { r.Model = model }

// collectDecisionsContent walks one input content block (or a plain string
// or a block array), collecting text for token estimation and media payloads
// as file metadata. It keeps base64 payloads out of the tokenizer text.
func collectDecisionsContent(node any, texts *[]string, files *[]*types.FileMeta) {
	switch value := node.(type) {
	case string:
		*texts = append(*texts, value)
	case []any:
		for _, item := range value {
			collectDecisionsContent(item, texts, files)
		}
	case map[string]any:
		if text, ok := value["text"].(string); ok {
			*texts = append(*texts, text)
			return
		}
		mimeType, _ := value["mime_type"].(string)
		if data, ok := value["data"].(string); ok && data != "" {
			*files = append(*files, &types.FileMeta{
				FileType: decisionsFileType(mimeType),
				Source:   types.NewFileSourceFromData(data, mimeType),
			})
			return
		}
		if uri, ok := value["uri"].(string); ok && uri != "" {
			*files = append(*files, &types.FileMeta{
				FileType: decisionsFileType(mimeType),
				Source:   types.NewURLFileSource(uri),
			})
		}
	}
}

// collectDecisionsQuestionText extracts the human-written strings of one
// question (instructions plus criteria descriptions) for token estimation.
func collectDecisionsQuestionText(raw json.RawMessage, texts *[]string) {
	var question struct {
		Instructions string          `json:"instructions"`
		Criteria     json.RawMessage `json:"criteria"`
	}
	if err := kitutil.Unmarshal(raw, &question); err != nil {
		*texts = append(*texts, string(raw))
		return
	}
	if question.Instructions != "" {
		*texts = append(*texts, question.Instructions)
	}
	var rubric []string
	if kitutil.Unmarshal(question.Criteria, &rubric) == nil {
		*texts = append(*texts, rubric...)
		return
	}
	var descriptions map[string]string
	if kitutil.Unmarshal(question.Criteria, &descriptions) == nil {
		for _, description := range descriptions {
			*texts = append(*texts, description)
		}
	}
}

func decisionsFileType(mimeType string) types.FileType {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return types.FileTypeImage
	case strings.HasPrefix(mimeType, "audio/"):
		return types.FileTypeAudio
	case strings.HasPrefix(mimeType, "video/"):
		return types.FileTypeVideo
	default:
		return types.FileTypeFile
	}
}

// DecodeGeminiDecisionsUsage extracts the token usage from a Decisions
// response. Counts are validated before any response is settled: missing or
// inconsistent usage fails the request so the reservation is refunded
// instead of settling a guessed charge.
func DecodeGeminiDecisionsUsage(body []byte) (*Usage, error) {
	var response struct {
		Usage *struct {
			TotalInputTokens  *int64 `json:"total_input_tokens"`
			TotalOutputTokens *int64 `json:"total_output_tokens"`
			TotalCachedTokens *int64 `json:"total_cached_tokens"`
			TotalTokens       *int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := kitutil.Unmarshal(body, &response); err != nil {
		return nil, errors.New("invalid Decisions response JSON")
	}
	usage := response.Usage
	if usage == nil || usage.TotalInputTokens == nil || usage.TotalOutputTokens == nil || usage.TotalTokens == nil {
		return nil, errors.New("missing Decisions usage")
	}
	totalCached := int64(0)
	if usage.TotalCachedTokens != nil {
		totalCached = *usage.TotalCachedTokens
	}
	for _, count := range []int64{*usage.TotalInputTokens, *usage.TotalOutputTokens, *usage.TotalTokens, totalCached} {
		if count < 0 || count > math.MaxInt32 {
			return nil, errors.New("invalid Decisions token count")
		}
	}
	if totalCached > *usage.TotalInputTokens {
		return nil, errors.New("inconsistent Decisions usage: cached tokens exceed input tokens")
	}
	return &Usage{
		PromptTokens:        int(*usage.TotalInputTokens),
		CompletionTokens:    int(*usage.TotalOutputTokens),
		TotalTokens:         int(*usage.TotalTokens),
		PromptTokensDetails: InputTokenDetails{CachedTokens: int(totalCached)},
	}, nil
}
