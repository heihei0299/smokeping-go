package web

import (
	"bytes"
	"context"
	"net/http"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
	"github.com/heihei0299/smokeping-go/internal/web/views"
)

func (s *Server) render(w http.ResponseWriter, r *http.Request, tmplName string, data contract.PageData) {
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

// activeProbes returns the target's probes that resolve to configured probe
// definitions, matching the series list the views package produces.
func activeProbes(rt *contract.Snapshot, target model.TargetSpec) []string {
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
	s.render(w, r, "home", contract.PageData{
		Title: "概览", Page: "overview",
		PresentationJSON: views.PresentationJSON(rt.Presentation),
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
	s.render(w, r, "target", contract.PageData{
		Title: target.Title, Page: "target",
		TargetID: target.ID, ProbeName: selected,
		SeriesKey:        model.AssignmentFor(target, rt.Probes[selected]).SeriesKey,
		PresentationJSON: views.PresentationJSON(rt.Presentation),
	})
}

func (s *Server) handleCompare(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		http.Error(w, "服务尚未就绪", http.StatusServiceUnavailable)
		return
	}
	s.render(w, r, "compare", contract.PageData{
		Title: "多主机对比", Page: "compare",
		PresentationJSON: views.PresentationJSON(rt.Presentation),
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
