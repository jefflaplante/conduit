//go:build manual

// Command modelbench measures how many chats an OpenAI-compatible model
// server serves well at the same time, to choose a provider's
// max_concurrent (docs/household-setup.md, "How many at once"):
//
//	go run -tags manual ./test/scripts/modelbench -url http://127.0.0.1:8000/v1 -model NAME
//
// It keeps the server busy for the whole run, so run it while nobody uses
// it. For 1, 2, 3, 4, 6 and 8 chats at once it prints the time to the first
// token and each chat's tokens per second, once with a long prompt all chats
// share (Conduit's case: the same system prompt) and once with prompts that
// differ. A key, if the server wants one, is read from MODELBENCH_KEY.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type bench struct {
	url, model, key string
	tokens          int
	client          *http.Client
}

// sample is one chat's answer.
type sample struct {
	first time.Duration // to the first token, thinking included
	rate  float64       // tokens per second after it
}

func main() {
	url := flag.String("url", "", "the server's base URL, with /v1")
	model := flag.String("model", "", "the model's name on that server")
	levels := flag.String("levels", "1,2,3,4,6,8", "how many chats at once, in turn")
	words := flag.Int("prompt-words", 6000, "length of the prompt")
	tokens := flag.Int("tokens", 128, "tokens each chat may answer with")
	minRate := flag.Float64("min-rate", 15, "the slowest tokens per second a person should see")
	maxFirst := flag.Duration("max-first", 5*time.Second, "the longest wait for the first token")
	limit := flag.Duration("timeout", 5*time.Minute, "give up on one chat after this long")
	flag.Parse()
	if *url == "" || *model == "" {
		flag.Usage()
		os.Exit(2)
	}
	b := &bench{url: strings.TrimRight(*url, "/"), model: *model, key: os.Getenv("MODELBENCH_KEY"), tokens: *tokens,
		client: &http.Client{Timeout: *limit}}
	var at []int
	for _, s := range strings.Split(*levels, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 1 || n > 64 {
			fail(fmt.Errorf("-levels: %q is not a number from 1 to 64", s))
		}
		at = append(at, n)
	}
	slices.Sort(at)

	run := time.Now().UnixNano() // no prompt was seen by an earlier run
	shared := prompt(fmt.Sprintf("shared %d", run), *words)
	if _, err := b.chat(context.Background(), shared, "Say hello."); err != nil { // loads the model, fills the cache
		fail(err)
	}
	fmt.Printf("%-8s %5s  %12s %12s  %10s %10s\n", "prompt", "chats", "first (mid)", "first (max)", "tok/s (mid)", "tok/s (min)")
	best := 0
	good := true
	for _, kind := range []string{"shared", "own"} {
		for _, n := range at {
			got, err := b.level(n, func(i int) string {
				if kind == "shared" {
					return shared
				}
				return prompt(fmt.Sprintf("own %d %d %d", run, n, i), *words)
			})
			if err != nil {
				fmt.Printf("%-8s %5d  failed: %v\n", kind, n, err)
				if kind == "shared" {
					good = false
				}
				break
			}
			firsts, rates := []time.Duration{}, []float64{}
			for _, s := range got {
				firsts, rates = append(firsts, s.first), append(rates, s.rate)
			}
			slices.Sort(firsts)
			slices.Sort(rates)
			slowest, latest := rates[0], firsts[len(firsts)-1]
			fmt.Printf("%-8s %5d  %12s %12s  %10.1f %10.1f\n", kind, n, firsts[len(firsts)/2].Round(time.Millisecond),
				latest.Round(time.Millisecond), rates[len(rates)/2], slowest)
			if kind == "shared" {
				good = good && slowest >= *minRate && latest <= *maxFirst
				if good {
					best = n
				}
			}
		}
	}
	fmt.Println()
	if best == 0 {
		fmt.Printf("Even one chat misses %.0f tokens/s or a first token within %s. Use max_concurrent 1, or a smaller model.\n", *minRate, *maxFirst)
		return
	}
	fmt.Printf("Suggested max_concurrent: %d (every chat had its first token within %s and at least %.0f tokens/s with the shared prompt)\n",
		best, *maxFirst, *minRate)
}

// level runs n chats at once.
func (b *bench) level(n int, promptFor func(i int) string) ([]sample, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make([]sample, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q := fmt.Sprintf("Question %d: describe item %d of the list in detail.", i, 10+i)
			if out[i], errs[i] = b.chat(ctx, promptFor(i), q); errs[i] != nil {
				cancel()
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return nil, err
		}
	}
	return out, nil
}

func (b *bench) chat(ctx context.Context, system, user string) (sample, error) {
	body, _ := json.Marshal(map[string]any{
		"model": b.model, "stream": true, "max_tokens": b.tokens, "temperature": 0,
		"stream_options": map[string]any{"include_usage": true},
		"messages":       []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": user}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return sample{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if b.key != "" {
		req.Header.Set("Authorization", "Bearer "+b.key)
	}
	start := time.Now()
	resp, err := b.client.Do(req)
	if err != nil {
		return sample{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return sample{}, fmt.Errorf("the server answered %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	var first, last time.Time
	pieces, counted := 0, 0
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data:")
		if !ok || strings.TrimSpace(data) == "[DONE]" {
			continue
		}
		var ev struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					Reasoning        string `json:"reasoning"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		if ev.Usage != nil {
			counted = ev.Usage.CompletionTokens
		}
		if len(ev.Choices) > 0 && ev.Choices[0].Delta.Content+ev.Choices[0].Delta.Reasoning+ev.Choices[0].Delta.ReasoningContent != "" {
			last = time.Now()
			if pieces == 0 {
				first = last
			}
			pieces++
		}
	}
	if err := lines.Err(); err != nil {
		return sample{}, err
	}
	if pieces == 0 {
		return sample{}, errors.New("the server sent no text")
	}
	if counted == 0 {
		counted = pieces // a server that does not count: a piece is about a token
	}
	s := sample{first: first.Sub(start)}
	if d := last.Sub(first).Seconds(); d > 0 && counted > 1 {
		s.rate = float64(counted-1) / d
	}
	return s, nil
}

// prompt is n words of made-up list, different from the first word on for
// another seed, so that no server reuses one for the other.
func prompt(seed string, n int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "List %s.\n", seed)
	for i := 0; i*8 < n; i++ {
		fmt.Fprintf(&sb, "Item %d is a box with %d small parts.\n", i, i*7%97)
	}
	return sb.String()
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "modelbench:", err)
	os.Exit(1)
}
