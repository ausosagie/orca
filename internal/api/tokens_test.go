package api

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTextTokens(t *testing.T) {
	// The token counts were reported by Ollama for llama3.1 (8B).
	tests := []struct {
		name   string
		text   string
		tokens int
	}{
		{name: "numbers_csv", text: "13.30,83.90,75.61,25.25,49.05,44.50,64.51,78.08,9.29,2.81,82.74,42.84,75.47,0.21,44.09,71.43,22.65,93.58,89.24,3.03,2.52,53.60,92.98,37.74,21.44,41.79,2.88,21.95,43.35,49.09,23.08,22.86,21.66,45.50,28.69,2.13,82.92,55.09,63.59,18.40,98.26,85.13,11.97,32.94,71.43,70.41,92.71,41.79,82.17,66.36,30.03,58.17,87.37,83.77,50.02,58.31,3.42,24.03,78.94,41.02,17.13,54.33,69.60,66.77,37.10,43.46,50.33,77.07,51.57,38.93,48.48,2.", tokens: 286},
		{name: "spaced_digits", text: "1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 4 5 6 7 8 9 1 2 3 ", tokens: 420},
		{name: "json", text: "[{\"id\": 0, \"ok\": true, \"v\": [0, 1]}, {\"id\": 1, \"ok\": true, \"v\": [1, 2]}, {\"id\": 2, \"ok\": true, \"v\": [2, 3]}, {\"id\": 3, \"ok\": true, \"v\": [3, 4]}, {\"id\": 4, \"ok\": true, \"v\": [4, 5]}, {\"id\": 5, \"ok\": true, \"v\": [5, 6]}, {\"id\": 6, \"ok\": true, \"v\": [6, 7]}, {\"id\": 7, \"ok\": true, \"v\": [7, 8]}, {\"id\": 8, \"ok\": true, \"v\": [8, 9]}, {\"id\": 9, \"ok\": true, \"v\": [9, 10]}, {\"id\": 10, \"ok\": true, \"v\": [10, 11]}, {\"id\": 11, \"ok\": tr", tokens: 231},
		{name: "english", text: "# Orca design\n\nOrca is a self-hosted server that makes many models, on your own devices and in the cloud, look like one. Apps connect as they would to Ollama or Anthropic, and Orca picks the model for each request.\n\n**Status:** Phase 0 (testing the risky assumptions). Results go in `findings.md`.\n\n**Terms:** a *node* is a device offering models. An *app* is anything sending requests. One device can be both.\n\n## Goals", tokens: 104},
		{name: "chinese", text: "我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。我们需要测试本地模型如何处理中文文本，并确认提示词的长度估计是否正确。", tokens: 264},
		{name: "emoji", text: "😀📦🧪😀😀🧪🦀🐳😀🦀🐳🎉🎉🚀🐳🚀🔥📦🎉😀🧪📦🧪🧪🎉😀😀📦😀🐳🔥😀😀🎉🚀🐳😀🎉🎉📦🔥🎉📦🧪🧪🦀🚀🎉🐳🎉🔥🦀📦🧪😀📦😀🚀🦀🧪🧪🚀🦀🎉📦📦📦📦🐳🔥🔥🦀🔥🔥🔥😀😀📦📦🧪🎉📦🎉📦🧪🐳🦀🦀😀🚀🧪😀🔥😀🔥🦀😀🧪🧪🔥😀🎉🚀🧪🚀🚀🐳🔥🦀🧪🎉😀🐳🧪🔥🔥🦀🦀📦🚀🎉🦀🎉😀🎉🎉🎉🦀🦀🎉🐳🔥🧪😀🔥📦📦🐳🐳😀🧪🦀🧪📦🧪🚀🔥🔥🦀😀🔥🚀📦🚀🎉🔥🦀🧪🎉😀🚀🐳🐳🔥😀🚀🎉😀😀🦀😀🚀😀😀😀🧪🧪😀😀🎉📦🎉🔥🔥🔥🎉🐳🎉🦀😀🎉📦😀🧪🧪🦀🚀😀🐳🚀🐳🎉🎉🐳🔥🚀😀🧪🐳🚀📦🐳🎉😀🔥🧪😀🚀📦🎉🎉🐳🚀😀🎉😀🚀🚀🎉🔥🔥🦀🎉😀🔥🎉🧪🧪🧪📦🦀🦀🚀🦀🎉📦🧪🐳🚀🎉🚀🦀🔥🔥🧪🧪🦀📦🧪🧪🧪🦀📦😀🧪🐳🔥🐳🔥🐳🐳🐳📦🐳🐳🐳🚀🔥🎉🧪🧪🐳🔥📦🔥🚀🦀🐳🧪📦🚀🐳🧪🚀🐳📦😀😀🎉🧪", tokens: 853},
		{name: "rare_script", text: "ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ሰላም ለሁሉም ሰው እንዴት ናችሁ ", tokens: 961},
		{name: "base64", text: "w5VBvKQYZPb5oLddPqT7gZJgNO/ZLM3eNBT1Wj+RpduOsO/ZM9QhyBQY7IBszIWg8rBsz6i3dKoJG+FfL12SV5UMeaedh9MeRy5EL8jh1PI2fh1gxnVaCKuQIPp9t1hFYOGf4jRJKJ3XoSu24cMF98mhYMwakM01bRH4D8RkOT/cRXbWyH4Q2eBz7U3YmbpT0Lc2kDQUKGcYMI0+re4XXKSFvsWx+qgMsypUO+U9G/Gyd2BKOnWesuVQhpG4V78B53gBMjx03hhCm8/5Zh+tIlDCBjmoXG9e7pSTgeAk7OPL6ztExWAPJEMskSnuOGM6GjRNE1DFuk/FpsqSVd68goMIX4Iv0K3mBcy942TeGYqZH6uZuVhP519IBt3buruKYmINytCvn25899rc1TwY3+q8eXCfnrGU9gwC", tokens: 303},
		{name: "hex", text: "2e191270a66acc3c46300cb074c816a5222f8da94671f18b6ba2b84d1250f0d9753b9716d4d91d71f6220cc2312e25df5961695b44b5fa3175f54f292cc478220d75347141a831eebea03bd5217e890b739045f41fae335d681c3d9121c25256128248f89e7ee6ceb891652c8e819a9124ff8b7d2c28717ab801250276817193db3ae53b1c5e6ae2054266e0f618049c6c6c340fa909b171e4bc88a7c386dc29264c71824faa5735a3d8d1fc166a7b66d9535cfe2e8046774b48931f67a59750ab401743e8216923489dcdfd24c7572b1b35", tokens: 235},
		{name: "caps", text: "THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN FOX JUMPS OVER THE LAZY DOG. THE QUICK BROWN", tokens: 139},
		{name: "log_lines", text: "2026-12-21T20:54:34.576-05:00 [state/agent-db] id=87a5ecd7-1aaf-482d-97c8 took=841ms\n2026-12-21T20:54:34.576-05:00 [state/agent-db] id=87a5ecd7-1aaf-482d-97c8 took=841ms\n2026-12-21T20:54:34.576-05:00 [state/agent-db] id=87a5ecd7-1aaf-482d-97c8 took=841ms\n2026-12-21T20:54:34.576-05:00 [state/agent-db] id=87a5ecd7-1aaf-482d-97c8 took=841ms\n2026-12-21T20:54:34.576-05:00 [state/agent-db] id=87a5ecd7-1aaf-482d-97c8 took=8", tokens: 233},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// A quarter of the context is kept free, which covers a slightly low
			// estimate. A very high one would refuse prompts that fit.
			low, high := test.tokens*8/10, test.tokens*2
			if got := textTokens(test.text); got < low || got > high {
				t.Errorf("textTokens = %d for %d real tokens, want %d to %d", got, test.tokens, low, high)
			}
		})
	}
}

func TestEstimatedTokens(t *testing.T) {
	photo := strings.Repeat("iVBORw0KGgo", 100_000)
	tests := []struct {
		name      string
		body      string
		low, high int
	}{
		{name: "message", body: `{"messages":[{"role":"user","content":"Reply with only the word OK."}]}`, low: 10, high: 40},
		{
			name: "image_in_anthropic_format",
			body: `{"messages":[{"content":[{"type":"image","source":{"type":"base64","data":"` + photo + `"}}]}]}`,
			low:  imageTokens, high: imageTokens + 50,
		},
		{
			name: "image_in_openai_format",
			body: `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + photo + `"}}]}]}`,
			low:  imageTokens, high: imageTokens + 50,
		},
		{
			name: "image_in_gemini_format",
			body: `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/heic","data":"` + photo + `"}}]}]}`,
			low:  imageTokens, high: imageTokens + 50,
		},
		{
			name: "image_in_gemini_tool_result",
			body: `{"contents":[{"parts":[{"functionResponse":{"name":"f","parts":[{"inlineData":{"data":"` + photo + `"}}]}}]}]}`,
			low:  imageTokens, high: imageTokens + 50,
		},
		{name: "tool_input_like_an_image", body: `{"messages":[{"content":[{"type":"tool_use","input":{"type":"image","source":"` + photo + `"}}]}]}`, low: 400_000, high: 2_000_000},
		{name: "text_next_to_an_image", body: `{"messages":[{"content":[{"type":"image","source":{},"caption":"` + photo + `"}]}]}`, low: 400_000, high: 2_000_000},
		{name: "text_that_mentions_an_image", body: `{"content":[{"type":"text","text":"` + photo + `"}]}`, low: 400_000, high: 2_000_000},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if !json.Valid([]byte(test.body)) {
				t.Fatal("Test body is not valid JSON")
			}
			if got := estimatedTokens([]byte(test.body)); got < test.low || got > test.high {
				t.Errorf("estimatedTokens = %d, want %d to %d", got, test.low, test.high)
			}
		})
	}
}
