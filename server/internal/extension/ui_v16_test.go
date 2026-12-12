package extension

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/i18n"
)

func fitChartView16(t *testing.T, raw string, version int) View {
	t.Helper()
	v := decodeVersionedView(t, raw)
	slot, _ := Slot("nav_page")
	if _, err := Fit(&v, slot, version, i18n.En); err != nil {
		t.Fatalf("Fit(%d): %v", version, err)
	}
	return v
}

func viewItemsJSON(t *testing.T, v View) string {
	t.Helper()
	b, err := json.Marshal(v.Sections[0].Items)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sameItems16(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("items\n got %s\nwant %s", got, want)
	}
}

const view16Health = `{"sections":[{"items":[
  {"type":"chart","key":"week","kind":"bar","title":"This week","unit":"steps","right_unit":"h","detail":"Last 7 days",
   "reference_lines":[{"value":8000,"label":"Goal","tone":"positive"}],
   "reference_bands":[{"from":7,"to":9,"label":"Normal","axis":"right"}],
   "series":[
     {"name":"Steps","points":[{"label":"Mon","value":9000},{"label":"Tue","value":0,"missing":true},{"label":"Wed","value":7000}]},
     {"name":"Sleep","kind":"line","axis":"right","points":[{"label":"Mon","value":7.5},{"label":"Tue","value":6},{"label":"Wed","value":0,"missing":true}]}
   ]}
]}]}`

func TestUIVersion16KeepsEveryChartField(t *testing.T) {
	if UIVersion != 16 {
		t.Fatalf("UIVersion = %d, want 16", UIVersion)
	}
	want := decodeVersionedView(t, view16Health)
	for _, version := range []int{16, 17} {
		got := fitChartView16(t, view16Health, version)
		sameItems16(t, viewItemsJSON(t, got), viewItemsJSON(t, want))
	}
}

func TestUIVersion16FitDualAxisMixedKinds(t *testing.T) {
	got := fitChartView16(t, view16Health, 15)
	// Tue is missing in Steps, Wed in Sleep: only Mon is left in both charts.
	sameItems16(t, viewItemsJSON(t, got), `[
	  {"type":"chart","key":"week#1","kind":"bar","title":"This week","unit":"steps",
	   "series":[{"name":"Steps","points":[{"label":"Mon","value":9000}]}]},
	  {"type":"chart","key":"week#2","kind":"line","title":"This week · Sleep","unit":"h","detail":"Last 7 days",
	   "series":[{"name":"Sleep","points":[{"label":"Mon","value":7.5}]}]}
	]`)
}

func TestUIVersion16FitSingleSeriesMissing(t *testing.T) {
	raw := `{"sections":[{"items":[{"type":"chart","key":"w","kind":"line","title":"Weight","unit":"kg",
	  "reference_lines":[{"value":60}],
	  "series":[{"points":[{"label":"1","value":61},{"label":"2","missing":true,"value":0},{"label":"3","value":60.4}]}]}]}]}`
	got := fitChartView16(t, raw, 15)
	sameItems16(t, viewItemsJSON(t, got), `[{"type":"chart","key":"w","kind":"line","title":"Weight","unit":"kg",
	  "series":[{"points":[{"label":"1","value":61},{"label":"3","value":60.4}]}]}]`)
}

func TestUIVersion16FitStaggeredMissingAcrossSeries(t *testing.T) {
	raw := `{"sections":[{"items":[{"type":"chart","kind":"line","series":[
	  {"name":"a","points":[{"label":"1","value":1},{"label":"2","value":0,"missing":true},{"label":"3","value":3},{"label":"4","value":4}]},
	  {"name":"b","points":[{"label":"1","value":5},{"label":"2","value":6},{"label":"3","value":0,"missing":true},{"label":"4","value":8}]}]}]}]}`
	got := fitChartView16(t, raw, 15)
	sameItems16(t, viewItemsJSON(t, got), `[{"type":"chart","kind":"line","series":[
	  {"name":"a","points":[{"label":"1","value":1},{"label":"4","value":4}]},
	  {"name":"b","points":[{"label":"1","value":5},{"label":"4","value":8}]}]}]`)
}

func TestUIVersion16FitAllMissingBecomesText(t *testing.T) {
	raw := `{"sections":[{"items":[{"type":"chart","key":"hr","kind":"line","title":"Heart rate","series":[
	  {"name":"a","points":[{"label":"1","value":0,"missing":true},{"label":"2","value":60}]},
	  {"name":"b","points":[{"label":"1","value":70},{"label":"2","value":0,"missing":true}]}]}]}]}`
	got := fitChartView16(t, raw, 15)
	sameItems16(t, viewItemsJSON(t, got), `[{"type":"text","key":"hr","text":"Heart rate · No data to draw"}]`)
	for _, l := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		if i18n.T(l, "extension-ui-fallback.chart_no_data") == "extension-ui-fallback.chart_no_data" {
			t.Fatalf("%s: chart_no_data is not translated", l)
		}
	}
	untitled := strings.Replace(raw, `"title":"Heart rate",`, "", 1)
	got = fitChartView16(t, untitled, 15)
	sameItems16(t, viewItemsJSON(t, got), `[{"type":"text","key":"hr","text":"No data to draw"}]`)
}

func TestUIVersion16FitMixedKindsOneAxis(t *testing.T) {
	raw := `{"sections":[{"items":[
	  {"type":"text","text":"Before"},
	  {"type":"chart","key":"k","kind":"bar","title":"Mix","unit":"kcal","stacked":true,"detail":"d","series":[
	    {"name":"In","points":[{"label":"1","value":1}]},
	    {"name":"Trend","kind":"line","points":[{"label":"1","value":2}]},
	    {"name":"Out","kind":"bar","points":[{"label":"1","value":3}]}]},
	  {"type":"text","text":"After"}]}]}`
	got := fitChartView16(t, raw, 15)
	sameItems16(t, viewItemsJSON(t, got), `[
	  {"type":"text","text":"Before"},
	  {"type":"chart","key":"k#1","kind":"bar","title":"Mix","unit":"kcal","stacked":true,
	   "series":[{"name":"In","points":[{"label":"1","value":1}]},{"name":"Out","points":[{"label":"1","value":3}]}]},
	  {"type":"chart","key":"k#2","kind":"line","title":"Mix · Trend","unit":"kcal","detail":"d",
	   "series":[{"name":"Trend","points":[{"label":"1","value":2}]}]},
	  {"type":"text","text":"After"}]`)
}

func TestUIVersion16FitMixedAndDualAxisOrderAndKeys(t *testing.T) {
	// The right axis comes first in the series, but the left axis's groups are drawn first.
	raw := `{"sections":[{"items":[{"type":"chart","key":"m","kind":"line","title":"T","unit":"L","right_unit":"R","series":[
	  {"name":"r1","axis":"right","kind":"bar","points":[{"label":"1","value":1}]},
	  {"name":"l1","points":[{"label":"1","value":2}]},
	  {"name":"r2","axis":"right","points":[{"label":"1","value":3}]},
	  {"name":"l2","kind":"area","axis":"left","points":[{"label":"1","value":4}]}]},
	  {"type":"chart","key":"m#9","kind":"bar","series":[{"points":[{"label":"1","value":1}]}]}]}]}`
	got := fitChartView16(t, raw, 15)
	items := got.Sections[0].Items
	type head struct{ key, kind, unit, title, first string }
	var heads []head
	keys := map[string]bool{}
	for _, e := range items {
		if keys[e.Key] {
			t.Fatalf("key %q twice", e.Key)
		}
		keys[e.Key] = true
		heads = append(heads, head{e.Key, e.Kind, e.Unit, e.Title, e.Series[0].Name})
	}
	want := []head{
		{"m#1", "line", "L", "T", "l1"},
		// area is drawn as a line by an app older than 6 only; at 15 it stays an area
		{"m#2", "area", "L", "T · l2", "l2"},
		{"m#3", "bar", "R", "T · r1", "r1"},
		{"m#4", "line", "R", "T · r2", "r2"},
		{"m#9", "bar", "", "", ""},
	}
	if !reflect.DeepEqual(heads, want) {
		t.Fatalf("charts\n got %+v\nwant %+v", heads, want)
	}
	// The same view fits to the same charts every time.
	again := fitChartView16(t, raw, 15)
	if viewItemsJSON(t, again) != viewItemsJSON(t, got) {
		t.Fatal("the fit is not deterministic")
	}
}

func TestUIVersion16FitAllRightAxisOneChart(t *testing.T) {
	raw := `{"sections":[{"items":[{"type":"chart","kind":"line","unit":"kg","right_unit":"%","series":[
	  {"name":"Fat","axis":"right","points":[{"label":"1","value":20}]}]}]}]}`
	got := fitChartView16(t, raw, 15)
	sameItems16(t, viewItemsJSON(t, got), `[{"type":"chart","kind":"line","unit":"%","series":[{"name":"Fat","points":[{"label":"1","value":20}]}]}]`)
}

func TestUIVersion16FitInPagesAndOlderVersions(t *testing.T) {
	raw := `{"pages":{"detail":{"sections":[{"items":[{"type":"chart","kind":"bar","series":[
	  {"name":"a","points":[{"label":"1","value":1},{"label":"2","value":0,"missing":true}]},
	  {"name":"b","kind":"line","axis":"right","points":[{"label":"1","value":2},{"label":"2","value":3}]}]}]}]}},
	  "sections":[{"items":[{"type":"text","text":"Root"}]}]}`
	for _, version := range []int{1, 2, 5, 6, 14, 15} {
		got := fitChartView16(t, raw, version)
		page, ok := got.Pages["detail"]
		if !ok {
			continue // an app too old for pages: they are left out
		}
		items := page.Sections[0].Items
		if len(items) != 2 {
			t.Fatalf("v%d: %d items in the page, want 2", version, len(items))
		}
		for _, e := range items {
			if wire.ChartUsesV16(&e) || len(e.Series[0].Points) != 1 {
				t.Fatalf("v%d: chart not fitted: %+v", version, e)
			}
		}
	}
}

func TestUIVersion16LeavesOlderChartsAlone(t *testing.T) {
	raw := `{"sections":[{"items":[
	  {"type":"chart","key":"a","kind":"bar","title":"Spend","unit":"$","stacked":true,"detail":"d","series":[
	    {"name":"x","tone":"positive","points":[{"label":"1","value":1,"display":"$1"}]},
	    {"name":"y","color":"blue","points":[{"label":"1","value":2}]}]},
	  {"type":"chart","kind":"donut","center":"3","series":[{"points":[{"label":"a","value":1},{"label":"b","value":2}]}]},
	  {"type":"chart","kind":"candlestick","rising":"red","series":[{"points":[{"label":"1","value":1,"open":1,"high":2,"low":0.5,"close":1}]}]}
	]}]}`
	v := decodeVersionedView(t, raw)
	before := viewItemsJSON(t, v)
	downgrade16(&v, i18n.En)
	if after := viewItemsJSON(t, v); after != before {
		t.Fatalf("downgrade16 changed an older view:\n%s\n%s", before, after)
	}
	for version := 1; version <= UIVersion; version++ {
		fitChartView16(t, raw, version)
	}
}

func TestUIVersion16LongKeyStaysInBounds(t *testing.T) {
	key := strings.Repeat("k", 128)
	raw := `{"sections":[{"items":[{"type":"chart","key":"` + key + `","kind":"bar","series":[
	  {"name":"a","points":[{"label":"1","value":1}]},{"name":"b","kind":"line","points":[{"label":"1","value":2}]}]}]}]}`
	got := fitChartView16(t, raw, 15)
	for _, e := range got.Sections[0].Items {
		if len(e.Key) > 128 || !strings.HasPrefix(e.Key, strings.Repeat("k", 126)) {
			t.Fatalf("key %q", e.Key)
		}
	}
}
