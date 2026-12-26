package web

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
)

// CompareOption is one series selectable on the multihost compare page.
type CompareOption struct {
	Key      string
	Label    string
	Selected bool
}

// DetailRangeView is one configured detail-graph time tier rendered on the
// target page. The browser fetches each tier independently from /api/v1/graph.
type DetailRangeView struct {
	Description  string
	RangeSeconds int64
}

// PageData is the view model shared by the HTML layout templates.
type PageData struct {
	Title          string
	Version        string
	Groups         []GroupView
	Target         TargetView
	Selected       SeriesView
	HasSelected    bool
	DetailRanges   []DetailRangeView
	Alerts         []AlertRecord
	Notifications  []NotificationRecord
	CompareOptions []CompareOption
	CompareKeys    string
	// CompareKeyList is the selected series list for hidden navigator form
	// fields; CompareKeys stays the comma-separated chart data attribute.
	CompareKeyList []string
	CompareCount   int
	// PresentationJSON carries the display configuration as escaped data for
	// the same-origin script; see layout.html and presentation.go.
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

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		http.Error(w, "服务尚未就绪", http.StatusServiceUnavailable)
		return
	}
	_, groups, err := s.buildViews(r.Context(), rt)
	if err != nil {
		s.deps.Logger.Error("build target views", "err", err)
		http.Error(w, "读取监控数据失败", http.StatusInternalServerError)
		return
	}
	notifications, err := s.buildNotifications(r.Context())
	if err != nil {
		s.deps.Logger.Error("build notification records", "err", err)
		http.Error(w, "读取通知状态失败", http.StatusInternalServerError)
		return
	}
	s.render(w, r, "home", PageData{
		Title: "概览", Groups: groups, Notifications: notifications,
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
	targets, _, err := s.buildViews(r.Context(), rt)
	if err != nil {
		s.deps.Logger.Error("build target views", "err", err)
		http.Error(w, "读取监控数据失败", http.StatusInternalServerError)
		return
	}
	var target *TargetView
	for i := range targets {
		if targets[i].ID == id {
			target = &targets[i]
			break
		}
	}
	if target == nil {
		http.NotFound(w, r)
		return
	}
	if len(target.Series) == 0 {
		http.NotFound(w, r)
		return
	}
	want := r.URL.Query().Get("probe")
	selected := target.Series[0]
	if want != "" {
		found := false
		for _, sv := range target.Series {
			if sv.ProbeName == want {
				selected = sv
				found = true
				break
			}
		}
		if !found {
			http.NotFound(w, r)
			return
		}
	}
	records, err := s.buildAlertRecords(r.Context())
	if err != nil {
		s.deps.Logger.Error("build alert records", "err", err)
		http.Error(w, "读取告警状态失败", http.StatusInternalServerError)
		return
	}
	alerts := make([]AlertRecord, 0)
	for _, rec := range records {
		if rec.SeriesKey == selected.Key {
			alerts = append(alerts, rec)
		}
	}
	ranges := rt.Presentation.Detail.Ranges
	if len(ranges) == 0 {
		ranges = config.DefaultPresentation().Detail.Ranges
	}
	detailRanges := make([]DetailRangeView, 0, len(ranges))
	for _, row := range ranges {
		detailRanges = append(detailRanges, DetailRangeView{
			Description:  row.Description,
			RangeSeconds: int64(row.Range / time.Second),
		})
	}
	s.render(w, r, "target", PageData{
		Title: target.Title, Target: *target, Selected: selected,
		HasSelected: true, DetailRanges: detailRanges, Alerts: alerts,
		PresentationJSON: presentationJSON(rt.Presentation),
	})
}

// handleCompare renders the multihost comparison page. Selected series are
// passed as repeated or comma-separated series_key query values and drawn by
// the same graph API the overview and detail charts use.
func (s *Server) handleCompare(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		http.Error(w, "服务尚未就绪", http.StatusServiceUnavailable)
		return
	}
	targets, _, err := s.buildViews(r.Context(), rt)
	if err != nil {
		s.deps.Logger.Error("build compare views", "err", err)
		http.Error(w, "读取监控数据失败", http.StatusInternalServerError)
		return
	}
	selected := make(map[string]bool)
	var requested []string
	for _, raw := range r.URL.Query()["series_key"] {
		for _, key := range strings.Split(raw, ",") {
			key = strings.TrimSpace(key)
			if key == "" || len(key) > 128 || selected[key] || len(requested) >= maxGraphSeries {
				continue
			}
			selected[key] = true
			requested = append(requested, key)
		}
	}
	options := make([]CompareOption, 0)
	known := make(map[string]bool)
	for _, t := range targets {
		for _, sv := range t.Series {
			label := t.Title + " / " + sv.ProbeName
			if t.Group != "" {
				label = t.Group + " / " + label
			}
			if sv.AgentID != "" {
				label += " @ " + sv.AgentID
			}
			known[sv.Key] = true
			options = append(options, CompareOption{Key: sv.Key, Label: label, Selected: selected[sv.Key]})
		}
	}
	valid := make([]string, 0, len(requested))
	for _, key := range requested {
		if known[key] {
			valid = append(valid, key)
		}
	}
	s.render(w, r, "compare", PageData{
		Title:            "多主机对比",
		CompareOptions:   options,
		CompareKeys:      strings.Join(valid, ","),
		CompareKeyList:   valid,
		CompareCount:     len(valid),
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
