package controller

import (
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

func filterPricingByUsableGroups(pricing []model.Pricing, usableGroup map[string]string, selectedGroup string) []model.Pricing {
	if len(pricing) == 0 {
		return pricing
	}
	if len(usableGroup) == 0 {
		return []model.Pricing{}
	}

	if _, visible := usableGroup[selectedGroup]; !visible {
		selectedGroup = ""
	}
	filtered := make([]model.Pricing, 0, len(pricing))
	for _, item := range pricing {
		// The pricing cache is shared by all viewers.
		groups := make([]string, 0, len(item.EnableGroup))
		for _, group := range item.EnableGroup {
			if _, ok := usableGroup[group]; ok || group == "all" {
				groups = append(groups, group)
			}
		}
		if len(groups) > 0 {
			item.EnableGroup = groups
			if len(item.ImageGroupExpr) > 0 {
				projectImageGroupPricing(&item, usableGroup, selectedGroup)
			}
			filtered = append(filtered, item)
		}
	}
	return filtered
}

// 只处理完整、简单的线性价格；条件表达式保持原意，不将某个分支冒充统一单价。
var imagePriceTier = regexp.MustCompile(`^(?:v1:)?tier\(\s*"[^"]+"\s*,\s*([^()]+)\)$`)
var imagePriceTerm = regexp.MustCompile(`^([a-z_]+)\s*\*\s*([0-9]+(?:\.[0-9]+)?)$`)
var imagePriceLabels = map[string]string{"p": "文本输入", "cr": "缓存输入", "img": "图片输入", "img_cr": "图片缓存输入", "c": "输出", "img_o": "图片输出"}

func describeImageTokenPrice(expr string) string {
	tier := imagePriceTier.FindStringSubmatch(strings.TrimSpace(expr))
	fallback := "自定义 Token 计费表达式（不含分组倍率）：" + expr
	if tier == nil {
		return fallback
	}
	seen := make(map[string]bool)
	var parts []string
	for term := range strings.SplitSeq(tier[1], "+") {
		match := imagePriceTerm.FindStringSubmatch(strings.TrimSpace(term))
		if match == nil || imagePriceLabels[match[1]] == "" || seen[match[1]] {
			return fallback
		}
		seen[match[1]] = true
		label := imagePriceLabels[match[1]]
		if match[1] == "c" && strings.Contains(tier[1], "img_o") {
			label = "文本输出"
		} else if match[1] == "cr" && strings.Contains(tier[1], "img_cr") {
			label = "文本缓存输入"
		}
		parts = append(parts, label+" $"+match[2])
	}
	return "每百万 Token 基础价（不含分组倍率）：" + strings.Join(parts, "，")
}

func projectImageGroupPricing(item *model.Pricing, usableGroup map[string]string, selectedGroup string) {
	prices := make(map[string]string)
	for _, group := range item.EnableGroup {
		if _, visible := usableGroup[group]; visible {
			if expr, ok := item.ImageGroupExpr[group]; ok {
				prices[group] = expr
			}
		}
	}
	item.ImageGroupExpr = prices // 不修改共享缓存，也不暴露其他分组。
	if len(prices) == 0 {
		return
	}
	var lines []string
	var commonExpr string
	uniform := len(prices) == len(item.EnableGroup)
	for _, group := range slices.Sorted(maps.Keys(prices)) {
		expr := prices[group]
		lines = append(lines, "普通生图【"+group+"】"+describeImageTokenPrice(expr)+"。")
		if commonExpr != "" && commonExpr != expr {
			uniform = false
		}
		commonExpr = expr
	}
	if len(prices) < len(item.EnableGroup) || item.HasTaskPlugin {
		lines = append(lines, "以上普通生图按 Token 计费；页面中的按张价仅适用于仍按张计费的其他入口。")
	}
	if item.Description != "" {
		lines = append(lines, item.Description)
	}
	item.Description = strings.Join(lines, "\n")

	expr := prices[selectedGroup]
	if selectedGroup == "" && uniform && !item.HasTaskPlugin {
		expr = commonExpr
	}
	// 没有独立 variant 时插件沿用模型字段，不能用普通生图价覆盖其任务价格。
	if expr == "" || (item.HasTaskPlugin && len(item.BillingPluginVariants) == 0) {
		return
	}
	item.BillingMode, item.BillingExpr = billing_setting.BillingModeTieredExpr, expr
	if len(item.BillingPluginVariants) == 0 {
		item.QuotaType, item.ModelPrice = 0, 0
	} else {
		item.OrdinaryPricing = true // ratio 插件仍要读取原 quota_type / model_price。
	}
}

func GetPricing(c *gin.Context) {
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	usableGroup := service.GetUserUsableGroups(userGroup)
	pricing := filterPricingByUsableGroups(model.GetPricing(), usableGroup, c.Query("group"))
	groupRatio := ratio_setting.GetGroupRatioCopy()
	for group := range groupRatio {
		if _, ok := usableGroup[group]; !ok {
			delete(groupRatio, group)
			continue
		}
		if userGroup != "" {
			if ratio, ok := ratio_setting.GetGroupGroupRatio(userGroup, group); ok {
				groupRatio[group] = ratio
			}
		}
	}

	c.JSON(200, gin.H{
		"success":            true,
		"data":               pricing,
		"vendors":            model.GetVendors(),
		"group_ratio":        groupRatio,
		"usable_group":       usableGroup,
		"supported_endpoint": model.GetSupportedEndpointMap(),
		"auto_groups":        service.GetUserAutoGroup(userGroup),
		"model_order":        service.BuildModelSquareOrder(pricing),
		"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
	})
}

type modelSquareUsage struct {
	ModelName  string `json:"model_name"`
	Icon       string `json:"icon,omitempty"`
	VendorName string `json:"vendor_name,omitempty"`
	VendorIcon string `json:"vendor_icon,omitempty"`
	Requests   int64  `json:"requests"`
	Tokens     int64  `json:"tokens"`
}

// GetModelSquareUsage lists every model of the model square, whichever group
// can see it, with its usage for the order preview.
func GetModelSquareUsage(c *gin.Context) {
	days := c.DefaultQuery("days", "7")
	if err := operation_setting.ValidateModelSquareOption("model_square_setting.sort_days", days); err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, err)
		return
	}
	dayCount, _ := strconv.Atoi(days)
	totals, err := service.GetModelUsageTotals(dayCount)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	usage := make(map[string]model.ModelUsageTotal, len(totals))
	for _, total := range totals {
		usage[total.ModelName] = total
	}
	pricing := model.GetPricing()
	vendors := make(map[int]model.PricingVendor)
	for _, vendor := range model.GetVendors() {
		vendors[vendor.ID] = vendor
	}
	rows := make([]modelSquareUsage, 0, len(pricing))
	for _, item := range pricing {
		vendor := vendors[item.VendorID]
		total := usage[item.ModelName]
		rows = append(rows, modelSquareUsage{
			ModelName:  item.ModelName,
			Icon:       item.Icon,
			VendorName: vendor.Name,
			VendorIcon: vendor.Icon,
			Requests:   total.Requests,
			Tokens:     total.Tokens,
		})
	}
	common.ApiSuccess(c, rows)
}

func ResetModelRatio(c *gin.Context) {
	defaultStr := ratio_setting.DefaultModelRatio2JSONString()
	err := model.UpdateOption("ModelRatio", defaultStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	err = ratio_setting.UpdateModelRatioByJSONString(defaultStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccessT(c, "Model ratios reset", nil)
}
