package helper

import (
	"errors"
	"fmt"
	"strings"

	rootcommon "github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/model_setting"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
)

func ModelMappedHelper(c *gin.Context, info *relaycommon.RelayInfo, request dto.Request) error {
	if info.ChannelMeta == nil {
		info.ChannelMeta = &relaycommon.ChannelMeta{}
	}

	// map model name
	modelMapping := c.GetString("model_mapping")
	if modelMapping != "" && modelMapping != "{}" {
		modelMap := make(map[string]string)
		err := rootcommon.Unmarshal([]byte(modelMapping), &modelMap)
		if err != nil {
			return fmt.Errorf("unmarshal_model_mapping_failed")
		}

		// 支持链式模型重定向，最终使用链尾的模型
		currentModel := info.OriginModelName
		visitedModels := map[string]bool{
			currentModel: true,
		}
		for {
			mappedModel, exists := modelMap[currentModel]
			baseModel := hostreasoning.BaseModelName(currentModel)
			if (!exists || mappedModel == "") && baseModel != currentModel {
				mappedModel, exists = modelMap[baseModel]
			}
			if exists && mappedModel != "" {
				// 模型重定向循环检测，避免无限循环
				if visitedModels[mappedModel] {
					if mappedModel == currentModel {
						if currentModel == info.OriginModelName {
							info.IsModelMapped = false
							return nil
						}

						info.IsModelMapped = true
						break
					}
					return errors.New("model_mapping_contains_cycle")
				}
				visitedModels[mappedModel] = true
				currentModel = mappedModel
				info.IsModelMapped = true
			} else {
				break
			}
		}
		if info.IsModelMapped {
			info.UpstreamModelName = currentModel
		}
	}

	if request != nil {
		request.SetModelName(info.UpstreamModelName)
	}
	return nil
}

// RouteNanoBanana keeps the requested ID for authorization and pricing. Only
// Google's own OpenAI facade is switched to native generateContent. Never
// redirect a third-party provider's credentials to Google.
func RouteNanoBanana(info *relaycommon.RelayInfo) {
	switch info.RelayMode {
	case relayconstant.RelayModeChatCompletions, relayconstant.RelayModeGemini, relayconstant.RelayModeImagesGenerations:
	default:
		return
	}
	name := strings.TrimPrefix(info.UpstreamModelName, "models/")
	if !model_setting.IsNanoBananaModel(name) {
		return
	}
	if info.ChannelType == constant.ChannelTypeOpenAI {
		const google = "https://generativelanguage.googleapis.com"
		if strings.TrimSuffix(info.ChannelBaseUrl, "/") != google+"/v1beta/openai" ||
			info.ChannelSetting.PassThroughBodyEnabled || model_setting.GetGlobalSettings().PassThroughRequestEnabled {
			return
		}
		info.ChannelBaseUrl = google
		info.ApiType = constant.APITypeGemini
	} else if info.ChannelType != constant.ChannelTypeGemini {
		return
	}
	info.UpstreamModelName = name
}
