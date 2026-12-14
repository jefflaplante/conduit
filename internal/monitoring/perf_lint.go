package monitoring

import (
	"bufio"
	"regexp"
	"strconv"
	"strings"
)

var (
	lintSampleRE = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? (\S+)$`)
	lintLabelRE  = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"$`)
)

// LintExposition reads Prometheus text and reports every sample that is
// malformed or carries a label outside what allowed declares: allowed is
// asked, per sample, for the values the label key may take on that metric
// (ok false = the key is not declared for it). The le label of a histogram
// bucket only has to be a number. It returns nil for a clean exposition.
//
// It is the label-hygiene check behind the tests that keep session keys,
// principals, names and other free text out of metric labels; it lives
// outside a test file so the gateway's test can run it over the whole
// /prometheus answer.
func LintExposition(text string, allowed func(metric, key string) (values []string, ok bool)) []string {
	var problems []string
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := lintSampleRE.FindStringSubmatch(line)
		if m == nil {
			problems = append(problems, "not a sample: "+line)
			continue
		}
		if _, err := strconv.ParseFloat(m[3], 64); err != nil {
			problems = append(problems, "value is not a number: "+line)
		}
		if m[2] == "" {
			continue
		}
		for _, pair := range strings.Split(m[2], ",") {
			kv := lintLabelRE.FindStringSubmatch(pair)
			if kv == nil {
				problems = append(problems, "bad label "+pair+": "+line)
				continue
			}
			key, value := kv[1], kv[2]
			if key == "le" {
				if _, err := strconv.ParseFloat(value, 64); err != nil {
					problems = append(problems, "le is not a number: "+line)
				}
				continue
			}
			values, ok := allowed(m[1], key)
			if !ok {
				problems = append(problems, "label key "+key+" is not declared: "+line)
				continue
			}
			found := false
			for _, v := range values {
				found = found || v == value
			}
			if !found {
				problems = append(problems, "label value "+key+"="+value+" is not declared: "+line)
			}
		}
	}
	return problems
}
