package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/gitea"
	"github.com/rehtt/runner_manager/internal/manager"
)

type Server struct {
	cfg *config.Config
	mgr *manager.Manager
	log *slog.Logger
}

func New(cfg *config.Config, mgr *manager.Manager, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{cfg: cfg, mgr: mgr, log: log}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("POST /v1/instances", s.withAPIKey(s.createInstance))
	mux.HandleFunc("DELETE /v1/instances/{id}", s.withAPIKey(s.destroyInstance))
	mux.HandleFunc("POST /v1/webhooks/gitea", s.giteaWebhook)
	return mux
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
	var body createBody
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	out, err := s.mgr.Create(r.Context(), manager.CreateInput{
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
	if err := s.mgr.Destroy(r.Context(), id, region, providerName); err != nil {
		s.writeMgrError(w, err)
		return
	}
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
	if ev.Action != "queued" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}
	if ev.WorkflowJob.ID == 0 {
		writeError(w, http.StatusBadRequest, "missing workflow_job.id")
		return
	}
	if !s.mgr.ReserveJob(ev.WorkflowJob.ID) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
		return
	}
	if !gitea.JobMatchesLabels(ev.WorkflowJob.Labels, s.cfg.Gitea.Labels) {
		s.mgr.ReleaseJob(ev.WorkflowJob.ID)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	in := manager.CreateInput{
		Provider:   s.cfg.Defaults.Provider,
		Image:      s.cfg.Defaults.Image,
		Region:     s.cfg.Defaults.Region,
		ChargeType: s.cfg.ResolveChargeType(""),
		JobID:      ev.WorkflowJob.ID,
	}
	keys := make(map[string]struct{}, len(s.cfg.LabelOverrides))
	for k := range s.cfg.LabelOverrides {
		keys[k] = struct{}{}
	}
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

	out, err := s.mgr.Create(r.Context(), in)
	if err != nil {
		s.mgr.ReleaseJob(ev.WorkflowJob.ID)
		s.log.Error("webhook create failed", "job_id", ev.WorkflowJob.ID, "err", err)
		s.writeMgrError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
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
