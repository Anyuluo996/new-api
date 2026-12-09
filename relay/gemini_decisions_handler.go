package relay

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// GeminiDecisionsHelper relays one non-streaming Gemini Decisions attempt
// through a Gemini-type channel. The client body is forwarded in the native
// Decisions protocol; the channel's model mapping still applies to the body's
// model field. Usage is settled from the upstream response before the body is
// echoed, so a failed decode refunds the reservation instead of guessing a
// charge.
func GeminiDecisionsHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {
	info.InitChannelMeta(c)
	if info.ChannelType != constant.ChannelTypeGemini {
		return types.NewError(errors.New("channel does not support the Gemini Decisions API"), types.ErrorCodeInvalidRequest)
	}
	original, ok := info.Request.(*dto.GeminiDecisionsRequest)
	if !ok {
		return types.NewErrorWithStatusCode(fmt.Errorf("invalid request type, expected *dto.GeminiDecisionsRequest, got %T", info.Request), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	// Each channel attempt starts from the client's original request.
	request := *original
	if err := helper.ModelMappedHelper(c, info, &request); err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}

	jsonData, err := common.Marshal(&request)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	if jsonData, newAPIError = requestplugin.Outbound(c, info, jsonData); newAPIError != nil {
		return newAPIError
	}
	// apply param override
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return newAPIErrorFromParamOverride(err)
		}
		// An override must not smuggle an invalid Decisions body upstream.
		var overridden dto.GeminiDecisionsRequest
		if err = common.Unmarshal(jsonData, &overridden); err == nil {
			err = overridden.Validate()
		}
		if err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
	}
	if newAPIError = requestplugin.Egress(c, info, jsonData); newAPIError != nil {
		return newAPIError
	}
	logger.LogDebug(c, "Gemini decisions request body: %s", jsonData)

	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	defer closer.Close()
	jsonData = nil

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)

	resp, err := adaptor.DoRequest(c, info, body)
	if err != nil {
		logger.LogError(c, common.LogText("Do gemini decisions request failed: %s", err.Error()))
		return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusBadGateway)
	}
	httpResp, ok := resp.(*http.Response)
	if !ok || httpResp == nil {
		return types.NewOpenAIError(errors.New("invalid Decisions HTTP response"), types.ErrorCodeDoRequestFailed, http.StatusBadGateway)
	}
	if httpResp.StatusCode != http.StatusOK {
		newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
		// reset status code 重置状态码
		service.ResetStatusCode(newAPIError, c.GetString("status_code_mapping"))
		return newAPIError
	}
	defer service.CloseResponseBodyGracefully(httpResp)

	info.SetFirstResponseTime()
	responseBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	logger.LogDebug(c, "Gemini decisions response body: %s", responseBody)

	usage, decodeErr := dto.DecodeGeminiDecisionsUsage(responseBody)
	if decodeErr != nil {
		return types.NewOpenAIError(decodeErr, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	// Flag content-filtered prompts like the generateContent path so
	// performance metrics and admin logs treat them as business rejections.
	if blockReason := ojson.GetBytes(responseBody, "promptFeedback.blockReason").Str; blockReason != "" {
		info.PerformanceBusinessRejection = true
		common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", blockReason))
	}

	service.PostTextConsumeQuota(c, info, usage, nil)
	service.IOCopyBytesGracefully(c, httpResp, responseBody)
	return nil
}
