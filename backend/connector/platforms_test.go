package connector

import (
	"reflect"
	"testing"
)

// 用例大多取自真实站点的分组名：不少 Grok / Claude 分组通过 OpenAI 兼容接口暴露，
// 接口层推断会归错平台，名字里的明确信号必须赢。
func TestRefinePlatforms(t *testing.T) {
	cases := []struct {
		name      string
		groupName string
		platforms []string
		want      []string
	}{
		{"grok 名字修正 openai 接口", "【Grok】 活动分组", []string{"openai"}, []string{"grok"}},
		{"grok 名字修正 anthropic 接口", "grok", []string{"anthropic"}, []string{"grok"}},
		{"xai 别名", "xai原生分组", []string{"openai"}, []string{"grok"}},
		{"无信号保留接口判定", "纯享视频", []string{"openai", "grok"}, []string{"openai", "grok"}},
		{"无信号保留空判定", "default", nil, nil},
		{"vertex 与 cc 不算信号", "[限时] Vertex官逆渠道 - CC", []string{"anthropic"}, []string{"anthropic"}},
		{"claude 名字一致不变", "Claude-Kiro【高并发-有缓存】", []string{"anthropic"}, []string{"anthropic"}},
		{"gpt 边界匹配", "gpt-image-2原生渠道", []string{"openai"}, []string{"openai"}},
		{"codex 归 openai", "codex-plus", nil, []string{"openai"}},
		{"中文邻接的 GPT", "临时特惠GPT", []string{"openai"}, []string{"openai"}},
		{"多信号取并集", "GPT+Claude混合", []string{"openai"}, []string{"anthropic", "openai"}},
		{"gemini 名字", "gemini大语言模型", []string{"openai"}, []string{"gemini"}},
		{"antigravity 名字", "Antigravity专用", []string{"openai"}, []string{"antigravity"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RefinePlatforms(tc.groupName, tc.platforms)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("RefinePlatforms(%q, %v) = %v, want %v", tc.groupName, tc.platforms, got, tc.want)
			}
		})
	}
}
