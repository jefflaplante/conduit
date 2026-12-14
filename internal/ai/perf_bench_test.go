package ai

import (
	"fmt"
	"strings"
	"testing"
)

// BenchmarkPerfParseSSEStream parses one streamed reply of n text deltas,
// the per-token path of every streamed turn. Pairs with the whole-gateway
// harness in test/scripts/perfbench.
//
//	go test ./internal/ai -run '^$' -bench 'Perf' -benchmem
func BenchmarkPerfParseSSEStream(b *testing.B) {
	for _, n := range []int{200, 4000} {
		b.Run(fmt.Sprintf("deltas=%d", n), func(b *testing.B) {
			var sb strings.Builder
			sb.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1200,\"output_tokens\":1}}}\n\n")
			sb.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			for i := 0; i < n; i++ {
				sb.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"some words of reply \"}}\n\n")
			}
			sb.WriteString("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			sb.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":900}}\n\n")
			sb.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			stream := sb.String()
			a := &AnthropicProvider{}
			sink := 0
			b.SetBytes(int64(len(stream)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp, err := a.parseSSEStream(strings.NewReader(stream), func(d string, done bool) { sink += len(d) })
				if err != nil || resp == nil {
					b.Fatalf("parse: %v", err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/delta")
		})
	}
}
