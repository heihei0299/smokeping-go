package web

import (
	"bytes"
	"context"
	"net/http"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
)

// DetailRangeView is one configured detail-graph time tier. The browser
// fetches each tier independently from /api/v1/graph.
type DetailRangeView struct {
	Description  string `json:"description"`
	RangeSeconds int64  `json:"range_seconds"`
}

// PageData is the minimal view model rendered into the HTML page shells.
// Page content is rendered client-side by the Vite/Preact bundles; the shell
// only carries navigation, presentation configuration and startup parameters.
type PageData struct {
	Title            string
	Version          string
	Page             string
	TargetID         string
	ProbeName        string
	SeriesKey        string
	PresentationJSON string
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, tmplName string, data PageData) {
	var buf bytes.Buffer
	data.Version = s.deps.Version
	tmpl := s.homeTmpl
	switch tmplName {
	case "target":
		tmpl = s.targetTmpl
	case "compare":
		tmpl = s.compareTmpl
	}
	if err := tmpl.ExecuteTemplate(&buf, "layout", data); err != nil {
		s.deps.Logger.Error("render template", "template", tmplName, "err", err)
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func detailRangeViews(rt *config.Runtime) []DetailRangeView {
	ranges := rt.Presentation.Detail.Ranges
	if len(ranges) == 0 {
		ranges = config.DefaultPresentation().Detail.Ranges
	}
	out := make([]DetailRangeView, 0, len(ranges))
	for _, row := range ranges {
		out = append(out, DetailRangeView{
			Description:  row.Description,
			RangeSeconds: int64(row.Range / time.Second),
		})
	}
	return out
}

// activeProbes returns the target's probes that resolve to configured probe
// definitions, matching the series list buildTargetView would produce.
func activeProbes(rt *config.Runtime, target model.TargetSpec) []string {
	out := make([]string, 0, len(target.Probes))
	for _, pn := range target.Probes {
		if _, ok := rt.Probes[pn]; ok {
			out = append(out, pn)
		}
	}
	return out
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		http.Error(w, "服务尚未就绪", http.StatusServiceUnavailable)
		return
	}
	s.render(w, r, "home", PageData{
		Title: "概览", Page: "overview",
		PresentationJSON: presentationJSON(rt.Presentation),
	})
}

func (s *Server) handleTarget(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		http.Error(w, "服务尚未就绪", http.StatusServiceUnavailable)
		return
	}
	id := r.PathValue("id")
	targetIdx := -1
	for i := range rt.Targets {
		if rt.Targets[i].ID == id {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		http.NotFound(w, r)
		return
	}
	target := rt.Targets[targetIdx]
	probes := activeProbes(rt, target)
	if len(probes) == 0 {
		http.NotFound(w, r)
		return
	}
	want := r.URL.Query().Get("probe")
	selected := probes[0]
	if want != "" {
		found := false
		for _, pn := range probes {
			if pn == want {
				selected = pn
				found = true
				break
			}
		}
		if !found {
			http.NotFound(w, r)
			return
		}
	}
	s.render(w, r, "target", PageData{
		Title: target.Title, Page: "target",
		TargetID: target.ID, ProbeName: selected,
		SeriesKey:        model.AssignmentFor(target, rt.Probes[selected]).SeriesKey,
		PresentationJSON: presentationJSON(rt.Presentation),
	})
}

func (s *Server) handleCompare(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		http.Error(w, "服务尚未就绪", http.StatusServiceUnavailable)
		return
	}
	s.render(w, r, "compare", PageData{
		Title: "多主机对比", Page: "compare",
		PresentationJSON: presentationJSON(rt.Presentation),
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if _, err := s.runtime(); err != nil {
		http.Error(w, "configuration unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.deps.Store.PingContext(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ready\n"))
}

// withRuntime is a tiny helper for handlers that need a non-nil runtime.
func (s *Server) withRuntime(w http.ResponseWriter) (*config.Runtime, bool) {
	rt, err := s.runtime()
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "configuration unavailable")
		return nil, false
	}
	return rt, true
}
