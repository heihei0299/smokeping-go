package web

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
	"github.com/heihei0299/smokeping-go/internal/web/views"
)

func walkHTML(n *html.Node, visit func(*html.Node)) {
	visit(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkHTML(c, visit)
	}
}

func findHTMLByID(t *testing.T, root *html.Node, id string) *html.Node {
	t.Helper()
	var found *html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		for _, attr := range n.Attr {
			if attr.Key == "id" && attr.Val == id {
				if found != nil {
					t.Fatalf("duplicate element id %q", id)
				}
				found = n
			}
		}
	})
	if found == nil {
		t.Fatalf("element id %q not found", id)
	}
	return found
}

func findHTMLByTag(t *testing.T, root *html.Node, tag string) *html.Node {
	t.Helper()
	var found *html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == tag {
			if found != nil {
				t.Fatalf("duplicate <%s> element", tag)
			}
			found = n
		}
	})
	if found == nil {
		t.Fatalf("<%s> element not found", tag)
	}
	return found
}

func findHTMLByClass(t *testing.T, root *html.Node, class string) *html.Node {
	t.Helper()
	var found *html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		for _, attr := range n.Attr {
			if attr.Key != "class" {
				continue
			}
			for _, c := range strings.Fields(attr.Val) {
				if c == class {
					if found != nil {
						t.Fatalf("duplicate element class %q", class)
					}
					found = n
				}
			}
		}
	})
	if found == nil {
		t.Fatalf("element class %q not found", class)
	}
	return found
}

func findHTMLLink(t *testing.T, root *html.Node, rel string) *html.Node {
	t.Helper()
	var found *html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "link" {
			return
		}
		for _, attr := range n.Attr {
			if attr.Key == "rel" && attr.Val == rel {
				if found != nil {
					t.Fatalf("duplicate link rel=%q", rel)
				}
				found = n
			}
		}
	})
	if found == nil {
		t.Fatalf("link rel=%q not found", rel)
	}
	return found
}

func htmlDataAttributes(n *html.Node) map[string]string {
	attrs := map[string]string{}
	for _, attr := range n.Attr {
		if strings.HasPrefix(attr.Key, "data-") {
			attrs[attr.Key] = attr.Val
		}
	}
	return attrs
}

func htmlAttr(n *html.Node, key string) string {
	for _, attr := range n.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}

func htmlText(n *html.Node) string {
	var b strings.Builder
	walkHTML(n, func(node *html.Node) {
		if node.Type == html.TextNode {
			b.WriteString(node.Data)
		}
	})
	return strings.TrimSpace(b.String())
}

func TestPageDataRenderContract(t *testing.T) {
	rt := testRuntime()
	rt.Presentation = settings.DefaultPresentation()
	probe := model.ProbeSpec{
		Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4,
		Samples: 5, Spacing: time.Second, Timeout: 2 * time.Second,
		Interval: time.Minute, PayloadSize: 56,
	}
	target := model.TargetSpec{ID: "alpha", Title: "Alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Targets = []model.TargetSpec{target}
	s := New(Deps{
		Config:  func() *contract.Snapshot { return rt },
		Version: "test-version",
		Logger:  testLogger(),
	})

	presentation := views.PresentationJSON(rt.Presentation)
	cases := []struct {
		name    string
		path    string
		page    string
		title   string
		preload string
		appData map[string]string
	}{
		{
			name: "home", path: "/", page: "overview",
			title: "概览 · SmokePing Go", preload: "/api/v1/targets",
			appData: map[string]string{"data-page": "overview"},
		},
		{
			name: "compare", path: "/compare", page: "compare",
			title: "多主机对比 · SmokePing Go", preload: "/api/v1/targets",
			appData: map[string]string{"data-page": "compare"},
		},
		{
			name: "target", path: "/target/alpha", page: "target",
			title: "Alpha · SmokePing Go", preload: "/api/v1/targets/alpha",
			appData: map[string]string{
				"data-page":       "target",
				"data-target-id":  "alpha",
				"data-probe":      "icmp",
				"data-series-key": model.AssignmentFor(target, probe).SeriesKey,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(s, http.MethodGet, tc.path, nil, "", "", false)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d body=%s", tc.path, rec.Code, rec.Body.String())
			}
			doc, err := html.Parse(strings.NewReader(rec.Body.String()))
			if err != nil {
				t.Fatalf("parse HTML: %v", err)
			}
			app := findHTMLByID(t, doc, "app")
			if got := htmlDataAttributes(app); !reflect.DeepEqual(got, tc.appData) {
				t.Fatalf("GET %s #app data attributes = %v, want %v", tc.path, got, tc.appData)
			}
			// The boot target identifies which page entry the shell starts.
			if got := htmlAttr(app, "data-page"); got != tc.page {
				t.Fatalf("GET %s #app data-page = %q, want %q", tc.path, got, tc.page)
			}
			page := findHTMLByID(t, doc, "page")
			wantPageData := map[string]string{"data-presentation": presentation}
			if got := htmlDataAttributes(page); !reflect.DeepEqual(got, wantPageData) {
				t.Fatalf("GET %s #page data attributes = %v, want %v", tc.path, got, wantPageData)
			}
			if got := htmlText(findHTMLByTag(t, doc, "title")); got != tc.title {
				t.Fatalf("GET %s title = %q, want %q", tc.path, got, tc.title)
			}
			if got := htmlText(findHTMLByClass(t, doc, "version")); got != "test-version" {
				t.Fatalf("GET %s version = %q, want %q", tc.path, got, "test-version")
			}
			if got := htmlAttr(findHTMLLink(t, doc, "preload"), "href"); got != tc.preload {
				t.Fatalf("GET %s preload href = %q, want %q", tc.path, got, tc.preload)
			}
		})
	}
}
