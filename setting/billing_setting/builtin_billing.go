package billing_setting

import (
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
)

// H3UsageSchema describes the facts supplied by the built-in H3 adaptor.
func H3UsageSchema() map[string]jsplugin.UsageFieldSchema {
	return map[string]jsplugin.UsageFieldSchema{
		"seconds": {Type: "number", Unit: "second", Description: jsplugin.LocalizedText{"en": "Video generation unit price", "zh": "视频生成单价"}},
	}
}

func StudioTaskUsageSchema(model string) map[string]jsplugin.UsageFieldSchema {
	switch model {
	case "h3":
		return H3UsageSchema()
	case constant.StudioASRModel:
		return map[string]jsplugin.UsageFieldSchema{
			"seconds": {Type: "number", Unit: "second", Description: jsplugin.LocalizedText{"en": "Audio duration", "zh": "音频时长"}},
		}
	case constant.StudioStorageModel:
		return map[string]jsplugin.UsageFieldSchema{
			"gb":             {Type: "number", Unit: "gb", Description: jsplugin.LocalizedText{"en": "Billable file size (GB)", "zh": "计费文件体积（GB）"}},
			"purpose":        {Type: "string", Enum: []string{"reference", "share", "renew"}, Description: jsplugin.LocalizedText{"en": "Storage purpose", "zh": "存储用途"}},
			"retention_days": {Type: "string", Enum: []string{"7", "15", "30"}, Description: jsplugin.LocalizedText{"en": "Retention period (days)", "zh": "保留天数"}},
			"region":         {Type: "string", Enum: []string{"cn", "ap"}, Description: jsplugin.LocalizedText{"en": "Storage region (cn / ap)", "zh": "存储地区（cn 中国 / ap 亚太）"}},
		}
	default:
		return nil
	}
}

// deepSeekPeak is DeepSeek's peak window: Monday to Friday, 09:00-12:00 and
// 14:00-18:00 Beijing time. The Chinese public holidays DeepSeek bills
// off-peak are not known in advance and bill at peak here.
const deepSeekPeak = `weekday("Asia/Shanghai") >= 1 && weekday("Asia/Shanghai") <= 5 && ((hour("Asia/Shanghai") >= 9 && hour("Asia/Shanghai") < 12) || (hour("Asia/Shanghai") >= 14 && hour("Asia/Shanghai") < 18))`

const deepSeekFlashExpr = deepSeekPeak + ` ? tier("peak", p * 0.3 + cr * 0.006 + c * 1.2) : tier("off_peak", p * 0.15 + cr * 0.003 + c * 0.6)`

// Built-in token prices use actual USD per million tokens. Keep new model
// defaults here instead of splitting them across the legacy ratio tables.
var builtinBillingExpr = map[string]string{
	// H3 task facts use USD per requested video second, not token units.
	"h3":                        constant.H3BillingExpr,
	constant.StudioStorageModel: constant.StudioStorageBillingExpr,
	// https://developers.openai.com/api/docs/pricing (Standard, 2026-09-09).
	// The Images API reports image output in output_tokens, normalized to c.
	"gpt-image-2":            `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	"gpt-image-2.5-sunburst": `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	"gpt-image-2.5-flare":    `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	// https://developers.openai.com/api/docs/models/gpt-6-astra
	// https://developers.openai.com/api/docs/pricing (Standard, 2026-10-22):
	// cc is the 30m cache write and cc12h the 12h write. The long-context
	// rates apply to the whole request.
	// Do not infer service-tier discounts from incoming request parameters:
	// channels filter service_tier by default, so it may not reach the upstream.
	"gpt-6-astra": `len <= 272000 ? tier("standard", p * 10 + c * 50 + cr * 1 + cc * 12.5 + cc12h * 25) : tier("long_context", p * 20 + c * 75 + cr * 2 + cc * 25 + cc12h * 50)`,
	// https://api-docs.deepseek.com/quick_start/pricing (2026-10-17). Off-peak
	// is half the peak price. deepseek-v4-flash and deepseek-v4-flash-vision-exp
	// run on V4.1 Flash and bill at the Flash price. Images bill as input
	// tokens, and there is no cache-write price.
	"deepseek-flash":               deepSeekFlashExpr,
	"deepseek-v4-flash":            deepSeekFlashExpr,
	"deepseek-v4-flash-vision-exp": deepSeekFlashExpr,
	"deepseek-v4-pro":              deepSeekPeak + ` ? tier("peak", p * 1.32 + cr * 0.044 + c * 3.96) : tier("off_peak", p * 0.66 + cr * 0.022 + c * 1.98)`,
	// The Search and Fetch API routing names: $0.75 per 1,000 successful
	// requests each, the same pricing page. The calls carry no tokens.
	constant.DeepSeekSearchModel: `tier("request", fixed(0.00075))`,
	constant.DeepSeekFetchModel:  `tier("request", fixed(0.00075))`,
}
