package test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/related"
	"github.com/bealerted/bealerted/internal/service"
)

var relatedNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func labelsOf(text string) model.LabelSet {
	set := model.LabelSet{}
	for part := range strings.SplitSeq(text, ",") {
		name, value, _ := strings.Cut(part, "=")
		set[model.LabelName(name)] = model.LabelValue(value)
	}
	return set
}

// burning is an alert that began some minutes ago. The labels after a > are those of what inhibits it.
func burning(labels string, minutes float64) related.Alert {
	labels, by, inhibited := strings.Cut(labels, ">")
	began := relatedNow.Add(-time.Duration(minutes * float64(time.Minute)))
	a := related.Alert{Labels: labelsOf(labels), StartsAt: began, Began: began}
	if inhibited {
		a.InhibitedBy = labelsOf(by)
	}
	return a
}

// usual is a past where 100 alerts are on 50 servers, in two datacenters and four teams.
func usual(more ...func(*related.Reader)) *related.History {
	var r related.Reader
	for i := range 100 {
		r.Add(labelsOf(fmt.Sprintf("alertname=A%d,host=srv-%d,datacenter=%s,team=t%d", i%10, i%50, []string{"paris", "lyon"}[i%2], i%4)), relatedNow.Add(-time.Duration(i+48)*time.Hour))
	}
	for _, add := range more {
		add(&r)
	}
	return r.History()
}

func describeRelated(r related.Report) string {
	var lines []string
	names := func(alerts []related.Alert) string {
		var list []string
		for _, a := range alerts {
			list = append(list, string(a.Labels["alertname"]))
		}
		return strings.Join(list, " ")
	}
	for _, g := range r.Groups {
		first := ""
		if g.First != nil {
			first = " first " + string(g.Alerts[*g.First].Labels["alertname"])
		}
		lines = append(lines, fmt.Sprintf("%s %s [%s]%s", g.Kind, g.Title, names(g.Alerts), first))
	}
	return strings.Join(append(lines, "alone ["+names(r.Alone)+"]"), "\n")
}

func TestRelated(t *testing.T) {
	twelve := []related.Alert{burning("alertname=Down,host=db-1", 10)}
	for i := range 11 {
		twelve = append(twelve, burning(fmt.Sprintf("alertname=E%d,instance=db-1:9100,team=t1", i), 8-float64(i)/10))
	}
	together := func(names ...string) func(*related.Reader) {
		return func(r *related.Reader) {
			for i := range 4 {
				for n, name := range names {
					r.Add(labelsOf("alertname="+name), relatedNow.Add(-time.Duration(i+3)*24*time.Hour+time.Duration(n)*time.Minute))
				}
			}
		}
	}
	for name, c := range map[string]struct {
		alerts []related.Alert
		past   *related.History
		want   string
	}{
		"none": {nil, nil, "alone []"},
		"a server, by two labels, without history": {append(twelve, burning("alertname=Other,host=db-2,team=t1", 8)), nil,
			"server db-1 [Down E0 E1 E2 E3 E4 E5 E6 E7 E8 E9 E10] first Down\nalone [Other]"},
		"the same, with history": {append(twelve, burning("alertname=Other,host=db-2,team=t1", 8)), usual(),
			"server db-1 [Down E0 E1 E2 E3 E4 E5 E6 E7 E8 E9 E10] first Down\nalone [Other]"},
		"a server in a label that is not only for servers": {[]related.Alert{burning("alertname=A,instance=db-1:9100", 5), burning("alertname=B,database=db-1", 5)}, nil, "server db-1 [A B]\nalone []"},
		"such a label alone is not a server":               {[]related.Alert{burning("alertname=A,database=db-1", 5), burning("alertname=B,database=db-1", 5)}, nil, "alone [A B]"},
		"short and long names":                             {[]related.Alert{burning("alertname=A,instance=db-1.example.com:9100", 5), burning("alertname=B,host=DB-1", 5)}, nil, "server db-1.example.com [A B]\nalone []"},
		"a short name of two servers": {[]related.Alert{burning("alertname=A,instance=db-1.paris:9100", 5), burning("alertname=B,host=db-1", 5), burning("alertname=C,host=db-1.lyon", 5)}, nil,
			"alone [A B C]"},
		"addresses":              {[]related.Alert{burning("alertname=A,instance=10.0.0.1:9100", 5), burning("alertname=B,instance=10.0.0.2:9100", 5), burning("alertname=C,instance=[2001:db8::1]:9100", 5), burning("alertname=D,host=2001:db8::1", 5)}, nil, "server 2001:db8::1 [C D]\nalone [A B]"},
		"a value that is common": {[]related.Alert{burning("alertname=A,host=3", 5), burning("alertname=B,shard=3", 5)}, nil, "alone [A B]"},
		"too far in time":        {[]related.Alert{burning("alertname=A,host=db-1", 60), burning("alertname=B,host=db-1", 40)}, nil, "alone [A B]"},
		"one after another":      {[]related.Alert{burning("alertname=A,host=db-1", 60), burning("alertname=B,host=db-1", 46), burning("alertname=C,host=db-1", 32)}, nil, "server db-1 [A B C] first A\nalone []"},
		"the only server says nothing": {[]related.Alert{burning("alertname=A,host=solo", 5), burning("alertname=B,host=solo", 5)}, func() *related.History {
			var r related.Reader
			for i := range 30 {
				r.Add(labelsOf(fmt.Sprintf("alertname=A%d,host=solo", i)), relatedNow.Add(-99*time.Hour))
			}
			return r.History()
		}(), "alone [A B]"},
		"a datacenter": {func() (list []related.Alert) {
			for i := range 20 {
				list = append(list, burning(fmt.Sprintf("alertname=D%d,host=srv-%d,datacenter=paris", i%2, i/2), 5))
			}
			return list
		}(), usual(), "label datacenter: paris [" + strings.TrimSpace(strings.Repeat("D0 ", 10)+strings.Repeat("D1 ", 10)) + "]\nalone []"},
		"a rare label":                       {[]related.Alert{burning("alertname=A,customer=acme", 5), burning("alertname=B,customer=acme", 6), burning("alertname=C,customer=acme", 7), burning("alertname=D,customer=other", 6)}, usual(), "label customer: acme [C B A] first C\nalone [D]"},
		"a rare label, without history":      {[]related.Alert{burning("alertname=A,customer=acme", 5), burning("alertname=B,customer=acme", 6), burning("alertname=C,customer=acme", 7)}, nil, "alone [C B A]"},
		"a common label":                     {[]related.Alert{burning("alertname=A,team=t1", 5), burning("alertname=B,team=t1", 6), burning("alertname=C,team=t1", 7)}, usual(), "alone [C B A]"},
		"what an alert is does not count":    {[]related.Alert{burning("alertname=A,severity=odd,level=odd", 5), burning("alertname=A,severity=odd,level=odd,n=1", 5), burning("alertname=A,severity=odd,level=odd,n=2", 5)}, usual(), "alone [A A A]"},
		"an inhibition rule, whenever":       {[]related.Alert{burning("alertname=Cluster", 500), burning("alertname=A,x=1>alertname=Cluster", 5), burning("alertname=B>alertname=Cluster", 50)}, nil, "inhibition Cluster [Cluster B A] first Cluster\nalone []"},
		"an inhibition rule wins":            {[]related.Alert{burning("alertname=Cluster", 50), burning("alertname=A,host=h-1>alertname=Cluster", 5), burning("alertname=B,host=h-1", 5)}, nil, "inhibition Cluster [Cluster A] first Cluster\nalone [B]"},
		"an inhibition rule inside a server": {[]related.Alert{burning("alertname=A,host=h-1>alertname=Down,host=h-1", 7), burning("alertname=Down,host=h-1", 5), burning("alertname=B,host=h-1", 5)}, nil, "server h-1 [A B Down] first Down\nalone []"},
		"an inhibited alert that inhibits":   {[]related.Alert{burning("alertname=C>alertname=A", 9), burning("alertname=A>alertname=B", 8), burning("alertname=B", 5)}, nil, "inhibition B [C A B] first B\nalone []"},
		"two that inhibit each other":        {[]related.Alert{burning("alertname=C>alertname=A", 9), burning("alertname=A>alertname=B", 8), burning("alertname=B>alertname=A", 5)}, nil, "inhibition A [C A B] first A\nalone []"},
		"an unknown inhibitor":               {[]related.Alert{burning("alertname=A>alertname=Gone", 5), burning("alertname=B>alertname=Gone", 5)}, nil, "alone [A B]"},
		"the past":                           {[]related.Alert{burning("alertname=DB", 6), burning("alertname=Shop", 4), burning("alertname=Other", 5)}, usual(together("DB", "Shop")), "past DB [DB Shop] first DB\nalone [Other]"},
		"the past completes a server": {[]related.Alert{burning("alertname=A,host=h-1", 6), burning("alertname=DB,host=h-1", 6), burning("alertname=Shop", 4)}, usual(func(r *related.Reader) {
			for i := range 3 {
				at := relatedNow.Add(-time.Duration(i+3) * 24 * time.Hour)
				r.Add(labelsOf("alertname=DB,host=h-1"), at)
				r.Add(labelsOf("alertname=Shop"), at.Add(-14*time.Minute))
			}
		}), "server h-1 [A DB Shop]\nalone []"},
		"one that always starts is related to nothing": {[]related.Alert{burning("alertname=Noise", 6), burning("alertname=Shop", 4)}, usual(func(r *related.Reader) {
			for i := range 24 * 20 {
				r.Add(labelsOf("alertname=Noise"), relatedNow.Add(-time.Duration(i+3)*time.Hour))
				if i%100 == 0 {
					r.Add(labelsOf("alertname=Shop"), relatedNow.Add(-time.Duration(i+3)*time.Hour))
				}
			}
		}), "alone [Noise Shop]"},
		"the past, too far now": {[]related.Alert{burning("alertname=DB", 60), burning("alertname=Shop", 4)}, usual(together("DB", "Shop")), "alone [DB Shop]"},
	} {
		t.Run(name, func(t *testing.T) {
			report := related.Find(c.alerts, c.past)
			got := describeRelated(report)
			if got != c.want {
				t.Errorf("got\n%s\nwant\n%s", got, c.want)
			}
			for _, g := range report.Groups {
				t.Log(g.Reason, g.FirstReason, "|", g.Alerts[len(g.Alerts)-1].Why)
				if g.Reason == "" || (g.First == nil) != (g.FirstReason == "") {
					t.Errorf("no reason: %+v", g)
				}
			}
		})
	}
}

// The numbers of the reason are those of the group, also when an inhibition moves an alert.
func TestRelatedReason(t *testing.T) {
	for name, c := range map[string]struct {
		alerts []related.Alert
		want   string
	}{
		"one leaves": {[]related.Alert{
			burning("alertname=Cluster,rack=r", 90), burning("alertname=A,host=h-1", 9), burning("alertname=B,host=h-1", 5), burning("alertname=C,host=h-1>alertname=Cluster,rack=r", 5),
		}, `server h-1: These 2 alerts started within 4m and have host="h-1", of the 3 that started then.; inhibition Cluster: An inhibition rule of the configuration relates these alerts.`},
		"one comes": {[]related.Alert{
			burning("alertname=A,host=h-1", 9), burning("alertname=B,host=h-1", 5), burning("alertname=C>alertname=A,host=h-1", 1),
		}, `server h-1: 2 of these alerts started within 4m and have host="h-1". The others have their own reason.`},
		"only one remains": {[]related.Alert{
			burning("alertname=Cluster,rack=r", 90), burning("alertname=A,host=h-1", 9), burning("alertname=B,host=h-1>alertname=Cluster,rack=r", 5), burning("alertname=C>alertname=A,host=h-1", 1),
		}, "inhibition Cluster: An inhibition rule of the configuration relates these alerts.; inhibition A: An inhibition rule of the configuration relates these alerts."},
	} {
		var got []string
		for _, g := range related.Find(c.alerts, nil).Groups {
			got = append(got, fmt.Sprintf("%s %s: %s", g.Kind, g.Title, g.Reason))
		}
		slices.Sort(got)
		want := strings.Split(c.want, "; ")
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: got\n%s\nwant\n%s", name, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// Each alert is there once, whatever the labels, and the same answer comes from another order.
func TestRelatedKeepsAll(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 300 {
		var list []related.Alert
		seen := map[model.Fingerprint]bool{}
		for range random.IntN(40) {
			text := fmt.Sprintf("alertname=A%d,host=h-%d,rack=r-%d,team=t%d", random.IntN(5), random.IntN(8), random.IntN(4), random.IntN(3))
			if len(list) > 0 && random.IntN(4) == 0 {
				text += ">" + strings.Trim(strings.ReplaceAll(list[random.IntN(len(list))].Labels.String(), `"`, ""), "{}")
			}
			if a := burning(strings.ReplaceAll(text, ", ", ","), float64(random.IntN(90))); !seen[a.Labels.Fingerprint()] {
				seen[a.Labels.Fingerprint()] = true
				list = append(list, a)
			}
		}
		past := usual()
		report := related.Find(list, past)
		count := len(report.Alone)
		place := map[model.Fingerprint]int{}
		for i, g := range report.Groups {
			for _, a := range g.Alerts {
				place[a.Labels.Fingerprint()] = i + 1
			}
		}
		for _, a := range list {
			if by := a.InhibitedBy; by != nil && seen[by.Fingerprint()] && !by.Equal(a.Labels) && (place[a.Labels.Fingerprint()] == 0 || place[a.Labels.Fingerprint()] != place[by.Fingerprint()]) {
				t.Fatalf("%v is not with %v, which inhibits it", a.Labels, by)
			}
		}
		for _, g := range report.Groups {
			count += len(g.Alerts)
			if len(g.Alerts) < 2 {
				t.Fatalf("group of one: %+v", g)
			}
			for _, a := range g.Alerts {
				delete(seen, a.Labels.Fingerprint())
			}
		}
		for _, a := range report.Alone {
			delete(seen, a.Labels.Fingerprint())
		}
		if count != len(list) || len(seen) != 0 {
			t.Fatalf("%d alerts of %d, missing %v", count, len(list), seen)
		}
		want, _ := json.Marshal(report)
		random.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
		if got, _ := json.Marshal(related.Find(list, past)); string(got) != string(want) {
			t.Fatalf("another order gives\n%s\nand not\n%s", got, want)
		}
	}
}

// Alerts that nothing relates are rarely put together by a label.
func TestRelatedChance(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 4))
	one := func(i int) string {
		return fmt.Sprintf("alertname=A%d,service=s%d,datacenter=d%d,team=t%d,env=e%d", i, random.IntN(30), random.IntN(2), random.IntN(5), random.IntN(3))
	}
	var r related.Reader
	for i := range 400 {
		r.Add(labelsOf(one(i)), relatedNow.Add(-99*time.Hour))
	}
	past, wrong := r.History(), 0
	const tries = 2000
	for range tries {
		var list []related.Alert
		for i := range 12 {
			list = append(list, burning(one(1000+i), float64(random.IntN(15))))
		}
		if len(related.Find(list, past).Groups) > 0 {
			wrong++
		}
	}
	t.Logf("%d of %d", wrong, tries)
	if wrong > tries/50 {
		t.Errorf("%d sets of %d alerts are related by chance", wrong, tries)
	}
}

func TestRelatedHTTP(t *testing.T) {
	r := storedRunning(t, newChatServer(t).URL)
	startStored(t, r, withHistory)
	ask := func() (report struct {
		related.Report
		History bool
	}) {
		t.Helper()
		status, body := r.request("GET", "/api/bealerted/v1/related-alerts")
		if status != 200 || json.Unmarshal([]byte(body), &report) != nil || !strings.Contains(body, `"groups":[`) || !strings.Contains(body, `"alone":[`) {
			t.Fatalf("status %d: %s", status, body)
		}
		return report
	}
	if got := ask(); len(got.Groups)+len(got.Alone) != 0 || !got.History {
		t.Errorf("empty = %+v", got)
	}
	at := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	for _, labels := range []string{`"alertname":"A","host":"db-1"`, `"alertname":"B","instance":"db-1:9100"`, `"alertname":"C"`} {
		if status, body := r.post(fmt.Sprintf(`[{"labels":{%s},"annotations":{"summary":"hello"},"startsAt":%q}]`, labels, at)); status != 200 {
			t.Fatalf("status %d: %s", status, body)
		}
	}
	got := ask()
	if describeRelated(got.Report) != "server db-1 [A B]\nalone [C]" && describeRelated(got.Report) != "server db-1 [B A]\nalone [C]" {
		t.Errorf("got %s", describeRelated(got.Report))
	}
	if g := got.Groups[0]; g.Alerts[0].Annotations["summary"] != "hello" || !strings.Contains(g.Alerts[0].Why, "db-1") {
		t.Errorf("group = %+v", g)
	}
	r.stop()
	startStored(t, r, func(o *service.Options) { o.HistoryRetention = 0 })
	if got := ask(); got.History {
		t.Error("history without history")
	}
}

func BenchmarkRelated(b *testing.B) {
	var list []related.Alert
	for i := range 5000 {
		list = append(list, burning(fmt.Sprintf("alertname=A%d,host=srv-%d,datacenter=d%d,team=t%d,job=j%d,pod=p-%d,env=prod", i%40, i%900, i%3, i%7, i%20, i), float64(i%30)))
	}
	past := usual()
	for b.Loop() {
		if len(related.Find(slices.Clone(list), past).Groups) == 0 {
			b.Fatal("no group")
		}
	}
}
