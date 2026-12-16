// Command semeval measures how well a semantic-cache threshold separates questions that mean the same from
// questions that do not, on a set of labelled question pairs (loadtest/semantic/pairs.jsonl).
//
// Offline mode (default) embeds both questions of every pair and reports, per threshold, the hit rate (same-meaning
// pairs whose similarity reaches the threshold) and the false-hit rate (different-meaning pairs that reach it). The
// embedding comes from -embed-url (any OpenAI-compatible /v1/embeddings endpoint, such as the mock provider or a
// local model server) or, when that is empty, from the mock provider's lexical embedding computed in process.
//
// Gateway mode (-gateway) checks the same thing end to end: for every pair it asks question a, waits until the
// answer is in the exact cache, asks question b and records whether the gateway answered from the semantic cache.
// Each pair gets its own system prompt, so pairs never match each other's entries.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ssliu1/llm-gateway/internal/cache"
	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

type pair struct {
	A    string `json:"a"`
	B    string `json:"b"`
	Same bool   `json:"same"`
	Kind string `json:"kind"`
}

func main() {
	pairsPath := flag.String("pairs", "loadtest/semantic/pairs.jsonl", "labelled question pairs, one JSON object per line")
	embedURL := flag.String("embed-url", "", "OpenAI-compatible base URL to embed with (empty: in-process mock lexical embedding)")
	embedModel := flag.String("embed-model", "mock-embed-lexical", "model name sent to -embed-url")
	gateway := flag.String("gateway", "", "gateway base URL; when set, run the end-to-end check instead")
	key := flag.String("key", os.Getenv("GW_KEY"), "API key for -gateway (or -embed-url, if it needs one)")
	model := flag.String("model", "chat-default", "chat model alias for -gateway")
	flag.Parse()

	pairs, err := readPairs(*pairsPath)
	if err != nil {
		log.Fatal(err)
	}
	if *gateway != "" {
		if err := endToEnd(*gateway, *key, *model, pairs); err != nil {
			log.Fatal(err)
		}
		return
	}
	embed := func(text string) ([]float64, error) { return mockprovider.LexicalEmbedding(text), nil }
	if *embedURL != "" {
		embed = func(text string) ([]float64, error) { return embedHTTP(*embedURL, *key, *embedModel, text) }
	}
	if err := offline(pairs, embed); err != nil {
		log.Fatal(err)
	}
}

func readPairs(path string) ([]pair, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open pairs: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only: a close error cannot lose data
	var out []pair
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var p pair
		if err := json.Unmarshal(sc.Bytes(), &p); err != nil {
			return nil, fmt.Errorf("parse pair %q: %w", sc.Text(), err)
		}
		out = append(out, p)
	}
	return out, sc.Err()
}

func embedHTTP(baseURL, key, model, text string) ([]float64, error) {
	body, _ := json.Marshal(map[string]any{"model": model, "input": text})
	req, _ := http.NewRequest("POST", strings.TrimRight(baseURL, "/")+"/v1/embeddings", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding request: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != 200 || len(out.Data) == 0 {
		return nil, fmt.Errorf("embedding response: status %d, err %v", resp.StatusCode, err)
	}
	return out.Data[0].Embedding, nil
}

type scored struct {
	pair
	sim float64
}

// offline prints the similarity distribution and the hit / false-hit rate per threshold.
func offline(pairs []pair, embed func(string) ([]float64, error)) error {
	var all []scored
	for _, p := range pairs {
		a, err := embed(p.A)
		if err != nil {
			return err
		}
		b, err := embed(p.B)
		if err != nil {
			return err
		}
		all = append(all, scored{p, cache.Cosine(a, b)})
	}
	kinds := map[bool][]string{}
	count := map[string]int{}
	for _, s := range all {
		if count[s.Kind] == 0 {
			kinds[s.Same] = append(kinds[s.Same], s.Kind)
		}
		count[s.Kind]++
	}
	nSame, nDiff := 0, 0
	for _, s := range all {
		if s.Same {
			nSame++
		} else {
			nDiff++
		}
	}
	fmt.Printf("%d same-meaning pairs (%s), %d different-meaning pairs (%s)\n\n", nSame, describe(kinds[true], count),
		nDiff, describe(kinds[false], count))

	header := "| threshold | hit rate (same) |"
	for _, k := range kinds[true] {
		header += " " + k + " |"
	}
	header += " false-hit rate (different) |"
	for _, k := range kinds[false] {
		header += " " + k + " |"
	}
	fmt.Println(header)
	fmt.Println(strings.Repeat("|---", 3+len(kinds[true])+len(kinds[false])) + "|")
	for _, t := range []float64{0.5, 0.6, 0.65, 0.7, 0.75, 0.8, 0.85, 0.9, 0.95, 0.98} {
		reach := func(same bool, kind string) (int, int) {
			n, hit := 0, 0
			for _, s := range all {
				if s.Same == same && (kind == "" || s.Kind == kind) {
					n++
					if s.sim >= t {
						hit++
					}
				}
			}
			return hit, n
		}
		row := fmt.Sprintf("| %.2f | %s |", t, rate(reach(true, "")))
		for _, k := range kinds[true] {
			row += " " + rate(reach(true, k)) + " |"
		}
		row += " " + rate(reach(false, "")) + " |"
		for _, k := range kinds[false] {
			row += " " + rate(reach(false, k)) + " |"
		}
		fmt.Println(row)
	}

	sort.Slice(all, func(i, j int) bool { return all[i].sim > all[j].sim })
	fmt.Println("\nMost similar different-meaning pairs (the false hits a threshold must stay above):")
	shown := 0
	for _, s := range all {
		if !s.Same && shown < 8 {
			fmt.Printf("  %.3f  %q / %q\n", s.sim, s.A, s.B)
			shown++
		}
	}
	fmt.Println("\nLeast similar same-meaning pairs (the hits a threshold gives up):")
	shown = 0
	for i := len(all) - 1; i >= 0; i-- {
		if s := all[i]; s.Same && shown < 8 {
			fmt.Printf("  %.3f  %q / %q\n", s.sim, s.A, s.B)
			shown++
		}
	}
	return nil
}

func describe(kinds []string, count map[string]int) string {
	var parts []string
	for _, k := range kinds {
		parts = append(parts, fmt.Sprintf("%d %s", count[k], k))
	}
	return strings.Join(parts, ", ")
}

func rate(hit, n int) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%% (%d/%d)", 100*float64(hit)/float64(n), hit, n)
}

// endToEnd asks every pair through the gateway and counts semantic hits.
func endToEnd(gateway, key, model string, pairs []pair) error {
	run := make([]byte, 4)
	rand.Read(run)
	runID := hex.EncodeToString(run) // a fresh bucket per run and pair, so earlier runs cannot match
	hits := map[bool]int{}
	total := map[bool]int{}
	var lat []time.Duration
	for i, p := range pairs {
		system := fmt.Sprintf("semeval run %s pair %d", runID, i)
		// Ask a until the answer is in the exact cache: the gateway writes it after the response, during wrap-up.
		cached := false
		for try := 0; try < 50 && !cached; try++ {
			xc, _, err := ask(gateway, key, model, system, p.A)
			if err != nil {
				return err
			}
			cached = xc == "HIT"
			if !cached {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if !cached {
			return fmt.Errorf("pair %d: question a never reached the exact cache; is the cache on?", i)
		}
		xc, took, err := ask(gateway, key, model, system, p.B)
		if err != nil {
			return err
		}
		lat = append(lat, took)
		total[p.Same]++
		if xc == "SEMANTIC-HIT" {
			hits[p.Same]++
		}
	}
	fmt.Printf("gateway %s, run %s\n", gateway, runID)
	fmt.Printf("hit rate (same meaning): %s\n", rate(hits[true], total[true]))
	fmt.Printf("false-hit rate (different meaning): %s\n", rate(hits[false], total[false]))
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	fmt.Printf("latency of question b: median %v, max %v\n", lat[len(lat)/2], lat[len(lat)-1])
	return nil
}

func ask(gateway, key, model, system, question string) (xcache string, took time.Duration, err error) {
	body, _ := json.Marshal(map[string]any{
		"model": model, "temperature": 0, "max_tokens": 5,
		"messages": []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": question}},
	})
	req, _ := http.NewRequest("POST", strings.TrimRight(gateway, "/")+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("chat request: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	took = time.Since(start)
	if resp.StatusCode != 200 {
		return "", took, fmt.Errorf("chat request: status %d: %s", resp.StatusCode, b)
	}
	return resp.Header.Get("X-Cache"), took, nil
}
