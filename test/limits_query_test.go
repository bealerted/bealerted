package test

import (
	"fmt"
	"math/rand/v2"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"

	"github.com/bealerted/bealerted/internal/pattern"
	"github.com/bealerted/bealerted/internal/query"
)

// randomName writes a use of the template x<n> in a form that the library of MetricsQL understands.
func randomName(r *rand.Rand, n int) string {
	name := fmt.Sprint("x", n)
	digits := name[1:]
	texts := []string{
		`"` + name + `"`, `'` + name + `'`, "`" + name + "`", `"x"+"` + digits + `"`, `"x"+'` + digits + "'+``", `"\170` + digits + `"`, `"\x78` + digits + `"`, `"\u0078` + digits + `"`,
		`"\U00000078` + digits + `"`, `'\170` + digits + `'`, fmt.Sprint("s", n), fmt.Sprint(`"x"+d`, n), fmt.Sprint("s", n, `+""`), fmt.Sprint("o", n),
	}
	text := texts[r.IntN(len(texts))]
	return []string{
		name, `\x78` + digits, `SUM(` + name + `)`, `{__name__=` + text + `}`, `{__name__=` + text + `}`, `{"__name__"=` + text + `}`, `{\x5f_name__=` + text + `}`,
		`{__name__=` + text + ` or __name__=` + text + `}`, `{__name__=` + text + `,}`, `id(` + name + `)`, `id({__name__=` + text + `})`, `{__name__=` + text + `} # }` + "\n", `(` + name + `)`,
	}[r.IntN(13)]
}

// What is accepted is never long for the library, whatever the form of the names. The library itself tells
// what each expression becomes.
func TestLimitsTemplatesRandom(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	r := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // Only a test.
	long, short, failed, reasons := 0, 0, 0, map[string]int{}
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); {
		levels := 1 + r.IntN(16)
		// A name may be known before its template is.
		list := []string{"id(q) = q", "sum(q) = q"}
		for i := range levels + 1 {
			list = append(list, fmt.Sprintf(`s%d = "x%[1]d", d%[1]d = "%[1]d", o%[1]d = s%[1]d`, i))
		}
		list = append(list, `x0 = `+[]string{"a", `{a="b"}`, `up{a="b"}`, "rate(a[5m])", "1"}[r.IntN(5)])
		for i := 1; i <= levels; i++ {
			one := randomName(r, i-1)
			for range 1 + r.IntN(2) {
				one += " + " + randomName(r, i-1)
			}
			list = append(list, fmt.Sprintf("x%d = %s", i, one))
		}
		expr := "WITH (" + strings.Join(list, ", ") + ") " + randomName(r, levels)
		if levels > 10 && strings.Count(expr, "+") > 3*levels*2 && r.IntN(3) > 0 {
			continue // Only to save time.
		}
		if r.IntN(4) == 0 { // Filters only.
			list = []string{`x0 = {a="b"}`, `\\xg0 = {a="b"}`}
			for i := 1; i <= levels; i++ {
				list = append(list, fmt.Sprintf(`x%d = {x%d, "x%[2]d", c="%[1]d"}`, i, i-1), fmt.Sprintf(`\\xg%d = {"\xg%d", "\xg%[2]d", "x%[2]d"}`, i, i-1))
			}
			expr = "WITH (" + strings.Join(list, ", ") + fmt.Sprintf(`) up{"\xg%d"}`, levels)
		}
		err := query.MetricsQL.Check(expr)
		if err != nil && strings.Contains(err.Error(), "too long") {
			long++
			continue
		}
		parsed, libraryErr := metricsql.Parse(expr)
		if (err == nil) != (libraryErr == nil) {
			t.Fatalf("seed %d: %v, and %v for the library: %s", seed, err, libraryErr, expr)
		}
		if err != nil {
			failed++
			reasons[regexp.MustCompile(`"[^"]*"|x\d+|\{.*`).ReplaceAllString(err.Error(), "_")]++
			continue
		}
		short++
		if size := len(parsed.AppendString(nil)); size > 150_000+8*len(expr) {
			t.Fatalf("seed %d: %d bytes are accepted: %s", seed, size, expr)
		}
	}
	t.Logf("%d too long, %d accepted, %d with a mistake", long, short, failed)
	for reason, n := range reasons {
		t.Logf("%d: %.150s", n, reason)
	}
	if long < 20 || short < 20 {
		t.Error("the expressions are too much alike")
	}
}

// The filters of a template are written again for each group of its use, and the opposite.
func TestLimitsTemplateFilters(t *testing.T) {
	list := func(format, separator string, n int) string {
		all := make([]string, n)
		for i := range all {
			all[i] = fmt.Sprintf(format, i)
		}
		return strings.Join(all, separator)
	}
	for name, form := range map[string]string{
		"groups in the template": "WITH (t = {%[1]s}) t{%[2]s}",
		"groups in the use":      "WITH (t = {%[2]s}) t{%[1]s}",
		"by the name":            `WITH (t = {%[1]s}) {__name__="t",%[2]s}`,
		"by a joined name":       `WITH (t = {%[1]s}) {__name__="t"+"",%[2]s}`,
		"in an argument":         "WITH (t = {%[1]s}, f(q) = q + q) f(t{%[2]s})",
		"twice":                  "WITH (t = {%[1]s}, u = t{%[2]s}) u{z=\"1\"}",
		"with a range":           "WITH (t = {%[1]s}[5m]) rate(t{%[2]s})",
	} {
		for _, n := range []int{3, 10, 30, 100, 300} {
			expr := fmt.Sprintf(form, list(`a="%d"`, " or ", n), list(`b%d="1"`, ",", n))
			parsed, err := metricsql.Parse(expr)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			size := len(parsed.AppendString(nil))
			err = query.MetricsQL.Check(expr)
			if err == nil && size > 150_000 {
				t.Errorf("%s: %d bytes are accepted", name, size)
			}
			if err != nil && size < 20_000 {
				t.Errorf("%s: %d bytes are refused: %v", name, size, err)
			}
		}
	}
}

func TestLimitsPatternsInExpressions(t *testing.T) {
	large := strings.Repeat("x{1000}", 100)
	const refused = "the regular expressions are too large"
	for expr, language := range map[string]query.Language{
		`a{b=~"` + large + `"}`:                                         query.PromQL,
		`a{b!~'` + large + `'}`:                                         query.PromQL,
		"a{b=~`" + large + "`}":                                         query.PromQL,
		"a{c=`\\`,b=~\"" + large + "\",d=`\\`}":                         query.PromQL,
		`{"a","b"=~"` + large + `"}`:                                    query.PromQL,
		`sum(rate(a{b=~"` + large + `"}[5m])) > 1`:                      query.PromQL,
		`a # {` + "\n" + `{b=~"` + large + `"}`:                         query.PromQL,
		`a{b=~"` + strings.ReplaceAll(large, "{", `\173`) + `"}`:        query.PromQL,
		`a{b=~"` + strings.ReplaceAll(large, "{", `\x7b`) + `"} > 1`:    query.MetricsQL,
		`a{b=~"` + large + `"}`:                                         query.MetricsQL,
		`a{b=~"` + strings.ReplaceAll(large, "{", `{"+"`) + `"}`:        query.MetricsQL,
		`WITH (s = "` + large + `") a{b=~s}`:                            query.MetricsQL,
		`WITH (s = "` + large + `", f = {b=~s}) a{f}`:                   query.MetricsQL,
		`WITH (n = "{1000}", s = ` + sums("x", 100) + `) a{b=~s}`:       query.MetricsQL,
		`WITH (f(q) = q, s = f("` + large + `")) a{b=~s}`:               query.MetricsQL,
		`WITH (or = "` + large + `") a{b=~""+or}`:                       query.MetricsQL,
		`WITH (with = "` + large + `") a{b=~""+with}`:                   query.MetricsQL,
		`WITH (\\x41b = "` + large + `") a{b=~""+\x41b}`:                query.MetricsQL,
		`a{b=~"(?i)[` + strings.Repeat("B-\U0001E942", 300) + `]"}`:     query.MetricsQL,
		`a{b=~"(?i)[` + strings.Repeat(`\\x42-\\x{1E942}`, 300) + `]"}`: query.PromQL,
		`WITH (n = "{1000}", f(q) = {b=~q}) f(` + sums("x", 100) + `)`:  query.MetricsQL,
		`a:~"` + large + `" | stats count() x`:                          query.LogsQL,
		`{b=~'` + large + `'} | stats count() x`:                        query.LogsQL,
		`re(` + "`" + large + "`" + `) | stats count() x`:               query.LogsQL,
		`a:~"` + strings.ReplaceAll(large, "{", `\x7b`) + `" | count()`: query.LogsQL,
		`' "' a:~"` + large + `" | stats count() x`:                     query.LogsQL,
		`* | extract_regexp "(?P<a>` + large + `)" | stats count() x`:   query.LogsQL,
		`count_over_time({b=~"` + large + `"}[5m])`:                     query.LogQL,
		`count_over_time({b="c"} |~ "` + large + `" [5m])`:              query.LogQL,
		`count_over_time({b="c"} | regexp "(?P<a>` + large + `)" [5m])`: query.LogQL,
	} {
		start := time.Now()
		if err := language.Check(expr); err == nil || !strings.Contains(err.Error(), refused) || time.Since(start) > time.Second {
			t.Errorf("%s: %.90s: %v", language, expr, err)
		}
	}
	// What people write, with lists of many servers.
	var servers []string
	for i := range 2000 {
		servers = append(servers, fmt.Sprintf("server-%d.example.com", i), fmt.Sprintf("s%d.*", i))
	}
	for expr, language := range map[string]query.Language{
		`a{b=~"` + strings.Join(servers, "|") + `"}`:                                   query.PromQL,
		`a{b=~"` + strings.Join(servers, "|") + `", c=~"[a-z]{1,63}(\\.[a-z]{2,8})*"}`: query.MetricsQL,
		`WITH (env = "prod|test", f = {env=~env, job=~"(" + env + ")-.*"}) up{f} == 0`: query.MetricsQL,
		`a:~"` + strings.Join(servers, "|") + `" | stats count() x`:                    query.LogsQL,
		`count_over_time({b=~"` + strings.Join(servers, "|") + `"}[5m])`:               query.LogQL,
		`a{b=~"[a-z0-9]{8}-[a-z0-9]{4,12}"} > 0`:                                       query.PromQL,
	} {
		if err := language.Check(expr); err != nil {
			t.Errorf("%s: %.90s: %v", language, expr, err)
		}
	}
}

func sums(text string, n int) string {
	return strings.TrimSuffix(strings.Repeat(`"`+text+`" + n + `, n), " + ")
}

// The time to read an expression does not follow the square of its length.
func TestLimitsLongExpressions(t *testing.T) {
	for name, one := range map[string]struct {
		language query.Language
		expr     string
	}{
		"minus":      {query.PromQL, strings.Repeat("-(", 200_000) + "up" + strings.Repeat(")", 200_000)},
		"sums":       {query.PromQL, strings.Repeat("a+", 200_000) + "a"},
		"raw text":   {query.PromQL, "a{b=`\\`} + " + strings.Repeat("a+", 200_000) + "a + a{b=`\\`}"},
		"powers":     {query.MetricsQL, strings.Repeat("a^", 200_000) + "a"},
		"minuses":    {query.MetricsQL, strings.Repeat("-(", 200_000) + "up" + strings.Repeat(")", 200_000)},
		"subqueries": {query.LogsQL, strings.Repeat("a:in(", 50_000) + "a" + strings.Repeat(" | fields a)", 50_000) + " | stats count() x"},
		"nots":       {query.LogsQL, strings.Repeat("!", 200_000) + "a | stats count() x"},
		"quotes":     {query.LogsQL, strings.Repeat(`" `, 200_001) + "a | stats count() x"},
	} {
		start := time.Now()
		err := one.language.Check(one.expr)
		if spent := time.Since(start); err == nil || !strings.Contains(err.Error(), "the expression is too long") || spent > 3*time.Second {
			t.Errorf("%s: after %s: %.200v", name, spent, err)
		}
	}
	if _, err := query.HasTimeFilter(strings.Repeat("a:in(", 50_000)); err == nil || !strings.Contains(err.Error(), "the expression is too long") {
		t.Error(err)
	}
	// Just below the limit.
	for language, expr := range map[query.Language]string{
		query.PromQL: strings.Repeat("-(", 1600) + "up" + strings.Repeat(")", 1600), query.MetricsQL: strings.Repeat("a^", 2400) + "a",
		query.LogsQL: strings.Repeat("a:in(", 600) + "a" + strings.Repeat(" | fields a)", 600) + " | stats count() x",
	} {
		start := time.Now()
		if err := language.Check(expr); err != nil || time.Since(start) > 10*time.Second {
			t.Errorf("%s: after %s: %v", language, time.Since(start), err)
		}
		t.Logf("%s: %s", language, time.Since(start))
	}
}

func servers(count int) string {
	names := []string{"billing", "checkout", "search", "mail", "redis", "postgres", "kafka", "grafana", "ldap", "backup"}
	list := make([]string, count)
	for i := range list {
		list[i] = fmt.Sprintf("%s-%02d.dc1.example.com", names[i%10], i/10)
	}
	return strings.Join(list, "|")
}

// The expression of the needs is not copied without a limit.
func TestLimitsNeeds(t *testing.T) {
	start := time.Now()
	needs, err := query.MetricsQL.Needs("(" + strings.Repeat("a+", 90) + "a)" + strings.Repeat(" or b", 2300))
	if err != nil || len(needs) > 0 || time.Since(start) > 3*time.Second {
		t.Errorf("%d needs after %s, %v", len(needs), time.Since(start), err)
	}
	if needs, err := query.PromQL.Needs("a + b or c"); err != nil || len(needs) != 2 || len(needs[0]) != 2 {
		t.Errorf("%v, %v", needs, err)
	}
}

// The cost follows what the package regexp uses, in memory and in time.
func TestLimitsPatternCost(t *testing.T) {
	hosts := strings.Repeat(`db-12.example.com|`, 7000)
	for expr, large := range map[string]bool{
		"a": false, "x{100}": false, "(x{10}){100}": false, "x{1000}x{1000}x{1000}x{1000}": false, strings.Repeat("x{1000}", 6): true, strings.Repeat("(?:x{10}){100}", 6): true,
		strings.Repeat("[a-z]{0,1000}", 6): true, strings.Repeat("(.?){1000}", 4): true, strings.Repeat("(x|y){1000}", 6): true, strings.Repeat("x{1000,}", 6): true,
		strings.Repeat(`\pL`, 201): true, strings.Repeat("a", 131_073): true, strings.Repeat("a", 131_000): false, hosts: false, ".*" + strings.Repeat("a", 6000): false,
		"(": false, "x{2000}": false, "": false, `[\p{L}\p{N}_-]+(\.[a-z]{2,63}){1,5}`: false,
		"(?i)[a-zà-ÿ]+-[0-9a-f]{8}": false, "(?i)[" + strings.Repeat("B-\U0001E942", 10) + "]": true, "(?i)" + strings.Repeat(`[\x42-\x{1E942}]`, 10): true,
		"(?si:[" + strings.Repeat(`\102-\x{1E942}`, 10) + "])": true, "(?i)" + strings.Repeat("server-a|", 5000): false, "(?i)(srv01-eu|srv02-eu|proxy-a|2026-10-20).*": false, `(?i)\x41-\x{1E942}-\Q[B-` + "\U0001E942" + `]\E\[a-` + "\U0001E942" + `\]`: false,
		`(?i)[][:alpha:]\]\x41-\x{1E942}][^B-` + "\U0001E942]": true, `(?i)\Qa\E[B-` + "\U0001E942" + `]{2}[\101-\x{1E942}]`: true, "[" + strings.Repeat("B-\U0001E942", 300) + "]": false, "(.+\\.)?(" + hosts + ")": false,
	} {
		start := time.Now()
		err := new(pattern.Budget).Add(expr)
		if (err != nil) != large {
			t.Errorf("%.40s: %v", expr, err)
		}
		if spent := time.Since(start); spent > 5*time.Second {
			t.Errorf("%.40s: after %s", expr, spent)
		}
	}
	// What is accepted in a filter is quick for each label.
	label := strings.Repeat("a", 60)
	for _, expr := range []string{".{0,450}b", "(.?){150}b", "(a*)*b", "(a|a|a|a){0,50}b", "a{0,20}a{0,20}a{0,20}b", ".*a.*a.*a.*a.*b", ".*" + strings.Repeat("a", 490), hosts[:65_000], "(prod|dev)-(" + servers(300) + ")", "(.+\\.)?(" + servers(300) + ")(:[0-9]+)?", servers(1000) + "|.*"} {
		budget := pattern.Budget{Filters: true}
		if err := budget.Add(expr); err != nil {
			t.Errorf("%.40s: %v", expr, err)
		}
		compiled, start := regexp.MustCompile("^(?:"+expr+")$"), time.Now()
		for range 20 {
			compiled.MatchString(label)
		}
		if spent := time.Since(start); spent > 5*time.Second { // Much less without the race detector.
			t.Errorf("%.40s: %s for 20 labels", expr, spent)
		} else {
			t.Logf("%.40s: %s for 20 labels", expr, spent)
		}
	}
	for _, expr := range []string{".{0,900}b.{0,200}", "(.?){501}", "(aa|bb){0,200}c{0,300}", ".*" + strings.Repeat("a", 1001), ".*" + strings.Repeat("aA.", 340) + "(?i:x)", strings.Repeat("a", 65_600), strings.Repeat("(", 900) + ".?" + strings.Repeat(")", 900) + "{2}", "[ab]" + strings.ReplaceAll(servers(4000), "|", "|[bc]")} {
		if err := (&pattern.Budget{Filters: true}).Add(expr); err == nil {
			t.Errorf("%.40s is accepted in a filter", expr)
		}
	}
	var budget pattern.Budget
	for i := range 100 {
		if err := budget.Add("x{1000}"); err != nil {
			if i < 4 || i > 6 {
				t.Errorf("refused after %d", i)
			}
			return
		}
	}
	t.Error("the expressions together have no limit")
}

// The library of MetricsQL keeps the expressions, and counts their characters instead of their memory.
func TestLimitsPatternsKept(t *testing.T) {
	live := func() uint64 {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc >> 20
	}
	before, highest := live(), uint64(0)
	for i := range 1500 { // Without a limit, more than 800 MB.
		if err := query.MetricsQL.Check(fmt.Sprintf(`a{b=~"x{1000}y{1000}z{1000}x{900}%d"}`, i)); err != nil {
			t.Fatal(err)
		}
		if i%100 == 99 {
			highest = max(highest, live())
		}
	}
	t.Logf("%d MB before, %d MB at most", before, highest)
	if highest > before+500 {
		t.Errorf("%d MB are kept", highest-before)
	}
}

// What counts the work of the templates is the code of the library that this program uses.
func TestLimitsLibrary(t *testing.T) {
	command := exec.Command("go", "run", "./internal/expansion/gen", "-check")
	command.Dir = ".."
	if out, err := command.CombinedOutput(); err != nil {
		t.Errorf("%v: %s", err, out)
	}
}
