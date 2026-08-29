package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/gitea"
	"github.com/rehtt/runner_manager/internal/manager"
	"github.com/rehtt/runner_manager/internal/store"
)

const createTimeout = 2 * time.Minute

type Server struct {
	cfg  *config.Config
	mgr  *manager.Manager
	kick func()
	log  *slog.Logger
	wg   sync.WaitGroup
}

func New(cfg *config.Config, mgr *manager.Manager, kick func(), log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	if kick == nil {
		kick = func() {}
	}
	return &Server{cfg: cfg, mgr: mgr, kick: kick, log: log}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("POST /v1/instances", s.withAPIKey(s.createInstance))
	mux.HandleFunc("DELETE /v1/instances/{id}", s.withAPIKey(s.destroyInstance))
	mux.HandleFunc("GET /v1/jobs", s.withAPIKey(s.listJobs))
	mux.HandleFunc("POST /v1/webhooks/gitea", s.giteaWebhook)
	mux.HandleFunc("POST /v1/bootstrap", s.bootstrap)
	return mux
}

func (s *Server) Wait() {
	s.wg.Wait()
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) withAPIKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-API-Key")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.APIKey)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

type createBody struct {
	Provider   string `json:"provider"`
	Image      string `json:"image"`
	Region     string `json:"region"`
	ChargeType string `json:"charge_type"`
}

func (s *Server) createInstance(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		r.Body = io.NopCloser(io.LimitReader(r.Body, 1<<16))
	}
	var body createBody
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), createTimeout)
	defer cancel()
	out, err := s.mgr.Create(ctx, manager.CreateInput{
		Provider:   body.Provider,
		Image:      body.Image,
		Region:     body.Region,
		ChargeType: body.ChargeType,
	})
	if err != nil {
		s.writeMgrError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) destroyInstance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	region := r.URL.Query().Get("region")
	providerName := r.URL.Query().Get("provider")
	ctx, cancel := context.WithTimeout(context.Background(), createTimeout)
	defer cancel()
	if err := s.mgr.Destroy(ctx, id, region, providerName); err != nil {
		s.writeMgrError(w, err)
		return
	}
	s.kick()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) giteaWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body")
		return
	}
	if err := gitea.VerifySignature(s.cfg.Gitea.WebhookSecret, body, r.Header.Get("X-Gitea-Signature"), r.Header.Get("X-Hub-Signature-256")); err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	event := r.Header.Get("X-Gitea-Event")
	if event != "" && event != "workflow_job" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}
	ev, err := gitea.ParseWorkflowJob(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid payload")
		return
	}
	switch ev.Action {
	case "queued":
		s.handleQueued(w, r, ev)
	case "completed", "cancelled":
		s.handleFinished(w, ev)
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
	}
}

func (s *Server) handleQueued(w http.ResponseWriter, r *http.Request, ev gitea.WorkflowJobEvent) {
	if ev.WorkflowJob.ID == 0 {
		writeError(w, http.StatusBadRequest, "missing workflow_job.id")
		return
	}
	if !gitea.JobMatchesLabels(ev.WorkflowJob.Labels, s.cfg.Gitea.Labels) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	in := manager.CreateInput{
		Provider:   s.cfg.Defaults.Provider,
		Image:      s.cfg.Defaults.Image,
		Region:     s.cfg.Defaults.Region,
		ChargeType: s.cfg.ResolveChargeType(""),
		JobID:      ev.WorkflowJob.ID,
		DeliveryID: firstNonEmpty(r.Header.Get("X-Gitea-Delivery"), r.Header.Get("X-GitHub-Delivery")),
	}
	keys := make(map[string]struct{}, len(s.cfg.LabelOverrides))
	for k := range s.cfg.LabelOverrides {
		keys[k] = struct{}{}
	}
	in.LimitLabel = gitea.LimitLabel(ev.WorkflowJob.Labels, s.cfg.Gitea.Labels, keys)
	if hit := gitea.FirstOverrideLabel(ev.WorkflowJob.Labels, keys); hit != "" {
		ov := s.cfg.LabelOverrides[hit]
		if ov.Image != "" {
			in.Image = ov.Image
		}
		if ov.Region != "" {
			in.Region = ov.Region
		}
		if ov.ChargeType != "" {
			in.ChargeType = ov.ChargeType
		}
		if ov.Provider != "" {
			in.Provider = ov.Provider
		}
	}

	already, err := s.mgr.Enqueue(in)
	if err != nil {
		s.log.Error("enqueue job failed", "job_id", ev.WorkflowJob.ID, "err", err)
		s.writeMgrError(w, err)
		return
	}
	if already {
		s.kick()
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
		return
	}
	s.kick()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

func (s *Server) handleFinished(w http.ResponseWriter, ev gitea.WorkflowJobEvent) {
	if ev.WorkflowJob.ID == 0 {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}
	jobID := ev.WorkflowJob.ID
	runnerName := ev.WorkflowJob.RunnerName
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), createTimeout)
		defer cancel()
		if err := s.mgr.FinishWorkflowJob(ctx, jobID, runnerName); err != nil {
			s.log.Error("finish job failed", "job_id", jobID, "err", err)
			return
		}
		s.kick()
	}()
	writeJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
}

type jobView struct {
	ID            int64  `json:"id"`
	JobID         int64  `json:"job_id,omitempty"`
	Origin        string `json:"origin"`
	Provider      string `json:"provider"`
	Image         string `json:"image,omitempty"`
	Region        string `json:"region,omitempty"`
	ChargeType    string `json:"charge_type,omitempty"`
	LimitLabel    string `json:"limit_label,omitempty"`
	State         string `json:"state"`
	InstanceID    string `json:"instance_id,omitempty"`
	Attempts      int    `json:"attempts"`
	NextAttemptAt int64  `json:"next_attempt_at"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	var (
		jobs []store.Job
		err  error
	)
	if state != "" {
		jobs, err = s.mgr.ListAll(state)
	} else {
		jobs, err = s.mgr.ListAll()
	}
	if err != nil {
		s.writeMgrError(w, err)
		return
	}
	total, err := s.mgr.CountActive("", "")
	if err != nil {
		s.writeMgrError(w, err)
		return
	}
	providers := map[string]int{}
	for name := range s.mgr.Providers() {
		n, err := s.mgr.CountActive(name, "")
		if err != nil {
			s.writeMgrError(w, err)
			return
		}
		if n > 0 {
			providers[name] = n
		}
	}
	views := make([]jobView, 0, len(jobs))
	for _, j := range jobs {
		views = append(views, jobView{
			ID:            j.ID,
			JobID:         j.JobID,
			Origin:        j.Origin,
			Provider:      j.Provider,
			Image:         j.Image,
			Region:        j.Region,
			ChargeType:    j.ChargeType,
			LimitLabel:    j.LimitLabel,
			State:         j.State,
			InstanceID:    j.InstanceID,
			Attempts:      j.Attempts,
			NextAttemptAt: j.NextAttemptAt,
			CreatedAt:     j.CreatedAt,
			UpdatedAt:     j.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"active": map[string]any{"total": total, "providers": providers},
		"jobs":   views,
	})
}

type bootstrapBody struct {
	Token      string `json:"token"`
	InstanceID string `json:"instance_id"`
}

func (s *Server) bootstrap(w http.ResponseWriter, r *http.Request) {
	var body bootstrapBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := s.mgr.Bootstrap(ctx, body.Token, body.InstanceID)
	if err != nil {
		s.writeMgrError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) writeMgrError(w http.ResponseWriter, err error) {
	var merr *manager.Error
	if errors.As(err, &merr) && merr.Status > 0 {
		writeError(w, merr.Status, merr.Message)
		return
	}
	s.log.Error("request failed", "err", err)
	writeError(w, http.StatusInternalServerError, err.Error())
}

func decodeOptionalJSON(r *http.Request, dest any) error {
	if r.Body == nil {
		return nil
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dest); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
