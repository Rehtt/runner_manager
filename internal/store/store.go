package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rehtt/runner_manager/internal/config"
)

const (
	StateReceived   = "received"
	StateCreating   = "creating"
	StateCreated    = "created"
	StateRegistered = "registered"
	StateDestroying = "destroying"
	StateFailed     = "failed"
	StateDestroyed  = "destroyed"
	StateAbandoned  = "abandoned"

	OriginWebhook = "webhook"
	OriginManual  = "manual"

	MaxBootstrapAttempts = 3
)

var ErrDuplicate = errors.New("duplicate job")
var ErrNotFound = errors.New("not found")
var ErrLimit = errors.New("instance limit reached")
var ErrBootstrap = errors.New("invalid bootstrap token")

var activeStates = []string{StateCreating, StateCreated, StateRegistered, StateDestroying}

type Job struct {
	ID                 int64  `gorm:"primaryKey;autoIncrement"`
	JobID              int64  `gorm:"-"`
	GiteaJobID         *int64 `gorm:"column:job_id;uniqueIndex"`
	HasJobID           bool   `gorm:"-"`
	DeliveryID         string
	Origin             string
	Provider           string `gorm:"not null"`
	Image              string
	Region             string
	ChargeType         string
	LimitLabel         string
	InstanceID         string `gorm:"index"`
	State              string `gorm:"not null;index"`
	BootstrapTokenHash string `gorm:"index"`
	BootstrapExpiresAt int64
	BootstrapAttempts  int
	Attempts           int
	NextAttemptAt      int64
	CreatedAt          int64 `gorm:"not null;autoCreateTime:false"`
	UpdatedAt          int64 `gorm:"not null;autoUpdateTime:false"`
	InstanceCreatedAt  int64
}

func (Job) TableName() string { return "jobs" }

func (j *Job) AfterFind(*gorm.DB) error {
	j.syncJobIDFromDB()
	return nil
}

func (j *Job) BeforeSave(*gorm.DB) error {
	j.syncJobIDToDB()
	return nil
}

func (j *Job) syncJobIDFromDB() {
	if j.GiteaJobID != nil {
		j.JobID = *j.GiteaJobID
		j.HasJobID = true
	} else {
		j.JobID = 0
		j.HasJobID = false
	}
}

func (j *Job) syncJobIDToDB() {
	if j.HasJobID && j.JobID != 0 {
		id := j.JobID
		j.GiteaJobID = &id
		return
	}
	if j.JobID != 0 {
		id := j.JobID
		j.GiteaJobID = &id
		j.HasJobID = true
		return
	}
	j.GiteaJobID = nil
	j.HasJobID = false
}

type EnqueueInput struct {
	JobID      int64
	DeliveryID string
	Provider   string
	Image      string
	Region     string
	ChargeType string
	LimitLabel string
}

type AdoptInput struct {
	JobID      int64
	HasJobID   bool
	Provider   string
	Region     string
	ChargeType string
	InstanceID string
	CreatedAt  time.Time
}

type Store struct {
	db    *gorm.DB
	mu    sync.Mutex
	ttl   time.Duration
	gcFor time.Duration
}

func Open(cfg *config.Config) (*Store, error) {
	path := cfg.Store.Path
	if dir := filepath.Dir(path); dir != "." && dir != "/" && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir store: %w", err)
		}
	}
	dsn := path
	if !strings.HasPrefix(path, "file:") {
		dsn = "file:" + path
	}
	dsn += "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Silent),
		DisableForeignKeyConstraintWhenMigrating: true,
		TranslateError:                           true,
	})
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("sql db: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&Job{}); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}
	return &Store{
		db:    db,
		ttl:   cfg.Manager.BootstrapTTL.Duration(),
		gcFor: cfg.Lifecycle.JobGCAfter.Duration(),
	}, nil
}

func (s *Store) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func (s *Store) Enqueue(in EnqueueInput) (already bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.JobID == 0 {
		return false, fmt.Errorf("job_id is required")
	}
	existing, err := s.getByJobIDLocked(in.JobID)
	if err == nil {
		if existing.State == StateFailed {
			return false, nil
		}
		if existing.State == StateDestroyed {
			if time.Now().Unix()-existing.UpdatedAt < int64(s.gcFor.Seconds()) {
				return true, nil
			}
			if err := s.db.Delete(&Job{}, existing.ID).Error; err != nil {
				return false, err
			}
		} else {
			return true, nil
		}
	} else if !errors.Is(err, ErrNotFound) {
		return false, err
	}
	now := time.Now().Unix()
	job := &Job{
		JobID:      in.JobID,
		HasJobID:   true,
		DeliveryID: in.DeliveryID,
		Origin:     OriginWebhook,
		Provider:   in.Provider,
		Image:      in.Image,
		Region:     in.Region,
		ChargeType: in.ChargeType,
		LimitLabel: in.LimitLabel,
		State:      StateReceived,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := s.db.Create(job).Error; err != nil {
		if isUnique(err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

func (s *Store) TryInsertManual(in EnqueueInput, limits config.Limits) (*Job, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	probe := Job{Provider: in.Provider, LimitLabel: in.LimitLabel}
	if !s.hasCapacityLocked(limits, probe) {
		return nil, "", ErrLimit
	}
	token, hash, exp := s.newBootstrapLocked()
	now := time.Now().Unix()
	job := &Job{
		DeliveryID:         in.DeliveryID,
		Origin:             OriginManual,
		Provider:           in.Provider,
		Image:              in.Image,
		Region:             in.Region,
		ChargeType:         in.ChargeType,
		LimitLabel:         in.LimitLabel,
		State:              StateCreating,
		BootstrapTokenHash: hash,
		BootstrapExpiresAt: exp,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := s.db.Create(job).Error; err != nil {
		return nil, "", err
	}
	job.syncJobIDFromDB()
	return job, token, nil
}

func (s *Store) ClaimNext(limits config.Limits) (*Job, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	var candidates []Job
	if err := s.db.Where(
		"state = ? OR (state = ? AND COALESCE(origin,'') != ? AND next_attempt_at <= ?)",
		StateReceived, StateFailed, OriginManual, now,
	).Order("id ASC").Find(&candidates).Error; err != nil {
		return nil, "", err
	}
	for i := range candidates {
		j := candidates[i]
		if !s.hasCapacityLocked(limits, j) {
			continue
		}
		token, hash, exp := s.newBootstrapLocked()
		if err := s.db.Model(&Job{}).Where("id = ?", j.ID).Updates(map[string]any{
			"state":                StateCreating,
			"bootstrap_token_hash": hash,
			"bootstrap_expires_at": exp,
			"bootstrap_attempts":   0,
			"updated_at":           now,
		}).Error; err != nil {
			return nil, "", err
		}
		j.State = StateCreating
		j.BootstrapTokenHash = hash
		j.BootstrapExpiresAt = exp
		j.BootstrapAttempts = 0
		j.UpdatedAt = now
		return &j, token, nil
	}
	return nil, "", nil
}

func (s *Store) MarkCreated(id int64, instanceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	return s.db.Model(&Job{}).Where("id = ?", id).Updates(map[string]any{
		"state":               StateCreated,
		"instance_id":         instanceID,
		"instance_created_at": now,
		"updated_at":          now,
	}).Error
}

// MarkAttemptFailed 记录一次创建失败。若 instance_id 已被 bootstrap 回填，说明实例真实存在，
// 转 created 交给生命周期回收而不是重开一台，此时返回 adopted=true。
func (s *Store) MarkAttemptFailed(id int64, maxAttempts int, base, maxDelay time.Duration) (adopted bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.getByIDLocked(id)
	if err != nil {
		return false, err
	}
	now := time.Now()
	if job.InstanceID != "" {
		return true, s.adoptExistingLocked(job, now)
	}
	attempts := job.Attempts + 1
	state := StateFailed
	next := now.Add(retryDelay(attempts, base, maxDelay)).Unix()
	if job.Origin == OriginManual || (maxAttempts > 0 && attempts >= maxAttempts) {
		state = StateAbandoned
		next = 0
	}
	return false, s.db.Model(&Job{}).Where("id = ?", id).Updates(map[string]any{
		"state":                state,
		"attempts":             attempts,
		"next_attempt_at":      next,
		"bootstrap_token_hash": "",
		"bootstrap_expires_at": 0,
		"updated_at":           now.Unix(),
	}).Error
}

// RequeueCreating 把重启时残留的 creating 行放回队列，不计入 attempts：
// 进程重启不代表这次创建真的被云端拒绝过。
func (s *Store) RequeueCreating(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.getByIDLocked(id)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	state := StateFailed
	if job.Origin == OriginManual {
		state = StateAbandoned
	}
	return s.db.Model(&Job{}).Where("id = ?", id).Updates(map[string]any{
		"state":                state,
		"next_attempt_at":      now,
		"bootstrap_token_hash": "",
		"bootstrap_expires_at": 0,
		"updated_at":           now,
	}).Error
}

// AdoptExisting 把已有 instance_id 的行拉回 created，交给 Reaper 的常规回收。
func (s *Store) AdoptExisting(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.getByIDLocked(id)
	if err != nil {
		return err
	}
	return s.adoptExistingLocked(job, time.Now())
}

func (s *Store) adoptExistingLocked(job *Job, now time.Time) error {
	updates := map[string]any{
		"state":                StateCreated,
		"bootstrap_token_hash": "",
		"bootstrap_expires_at": 0,
		"updated_at":           now.Unix(),
	}
	if job.InstanceCreatedAt <= 0 {
		updates["instance_created_at"] = now.Unix()
	}
	return s.db.Model(&Job{}).Where("id = ?", job.ID).Updates(updates).Error
}

func (s *Store) MarkRegistered(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	return s.db.Model(&Job{}).Where("id = ? AND state != ?", id, StateDestroying).Updates(map[string]any{
		"state":      StateRegistered,
		"updated_at": now,
	}).Error
}

func (s *Store) MarkDestroying(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	return s.db.Model(&Job{}).Where("id = ?", id).Updates(map[string]any{
		"state":      StateDestroying,
		"updated_at": now,
	}).Error
}

func (s *Store) MarkDestroyed(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	return s.db.Model(&Job{}).Where("id = ?", id).Updates(map[string]any{
		"state":                StateDestroyed,
		"bootstrap_token_hash": "",
		"bootstrap_expires_at": 0,
		"updated_at":           now,
	}).Error
}

func (s *Store) CancelQueued(jobID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.getByJobIDLocked(jobID)
	if err != nil {
		return err
	}
	if job.InstanceID != "" || job.State == StateCreated || job.State == StateRegistered || job.State == StateDestroying {
		return nil
	}
	now := time.Now().Unix()
	return s.db.Model(&Job{}).Where("id = ?", job.ID).Updates(map[string]any{
		"state":                StateDestroyed,
		"bootstrap_token_hash": "",
		"bootstrap_expires_at": 0,
		"updated_at":           now,
	}).Error
}

func (s *Store) ClaimBootstrap(token, instanceID string) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token == "" || instanceID == "" {
		return nil, ErrBootstrap
	}
	job, err := s.getByBootstrapHashLocked(HashToken(token))
	if err != nil {
		return nil, ErrBootstrap
	}
	if job.State != StateCreating && job.State != StateCreated {
		return nil, ErrBootstrap
	}
	if job.BootstrapExpiresAt > 0 && time.Now().Unix() > job.BootstrapExpiresAt {
		return nil, ErrBootstrap
	}
	if job.InstanceID != "" && job.InstanceID != instanceID {
		return nil, ErrBootstrap
	}
	if job.BootstrapAttempts >= MaxBootstrapAttempts {
		return nil, ErrBootstrap
	}
	now := time.Now().Unix()
	updates := map[string]any{
		"bootstrap_attempts": job.BootstrapAttempts + 1,
		"updated_at":         now,
	}
	if job.InstanceID == "" {
		updates["instance_id"] = instanceID
		job.InstanceID = instanceID
	}
	if err := s.db.Model(&Job{}).Where("id = ?", job.ID).Updates(updates).Error; err != nil {
		return nil, err
	}
	job.BootstrapAttempts++
	job.UpdatedAt = now
	return job, nil
}

func (s *Store) InvalidateBootstrap(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	return s.db.Model(&Job{}).Where("id = ?", id).Updates(map[string]any{
		"bootstrap_token_hash": "",
		"bootstrap_expires_at": 0,
		"updated_at":           now,
	}).Error
}

func (s *Store) GetByJobID(jobID int64) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getByJobIDLocked(jobID)
}

func (s *Store) GetByInstanceID(id string) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getByInstanceIDLocked(id)
}

func (s *Store) GetByID(id int64) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getByIDLocked(id)
}

func (s *Store) ListLifecycle() ([]Job, error) {
	return s.listByStates(StateCreated, StateRegistered)
}

func (s *Store) ListDestroying() ([]Job, error) {
	return s.listByStates(StateDestroying)
}

func (s *Store) ListReconcile() ([]Job, error) {
	return s.listByStates(StateReceived, StateCreating, StateCreated, StateRegistered, StateDestroying, StateFailed)
}

func (s *Store) ListAll(states ...string) ([]Job, error) {
	if len(states) == 0 {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []Job
		if err := s.db.Order("id ASC").Find(&out).Error; err != nil {
			return nil, err
		}
		return out, nil
	}
	return s.listByStates(states...)
}

func (s *Store) CountActive(provider, label string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.countActiveLocked(provider, label)
}

func (s *Store) Adopt(in AdoptInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.InstanceID == "" {
		return fmt.Errorf("instance id is required")
	}
	if _, err := s.getByInstanceIDLocked(in.InstanceID); err == nil {
		return nil
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	now := time.Now().Unix()
	created := in.CreatedAt.Unix()
	if created <= 0 {
		created = now
	}
	if in.HasJobID && in.JobID != 0 {
		if existing, err := s.getByJobIDLocked(in.JobID); err == nil {
			return s.db.Model(&Job{}).Where("id = ?", existing.ID).Updates(map[string]any{
				"instance_id":         in.InstanceID,
				"provider":            in.Provider,
				"region":              in.Region,
				"charge_type":         in.ChargeType,
				"state":               StateCreated,
				"instance_created_at": created,
				"updated_at":          now,
			}).Error
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	job := &Job{
		Provider:          in.Provider,
		Region:            in.Region,
		ChargeType:        in.ChargeType,
		InstanceID:        in.InstanceID,
		State:             StateCreated,
		CreatedAt:         created,
		UpdatedAt:         now,
		InstanceCreatedAt: created,
	}
	if in.HasJobID && in.JobID != 0 {
		job.JobID = in.JobID
		job.HasJobID = true
	}
	if err := s.db.Create(job).Error; err != nil && isUnique(err) {
		return nil
	} else if err != nil {
		return err
	}
	return nil
}

func (s *Store) GC() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Unix() - int64(s.gcFor.Seconds())
	return s.db.Where("state IN ? AND updated_at < ?", []string{StateDestroyed, StateAbandoned}, cutoff).Delete(&Job{}).Error
}

func (s *Store) hasCapacityLocked(limits config.Limits, j Job) bool {
	if limits.MaxInstances > 0 {
		n, err := s.countActiveLocked("", "")
		if err != nil || n >= limits.MaxInstances {
			return false
		}
	}
	if capN, ok := limits.Providers[j.Provider]; ok && capN > 0 {
		n, err := s.countActiveLocked(j.Provider, "")
		if err != nil || n >= capN {
			return false
		}
	}
	if j.LimitLabel != "" {
		if capN, ok := limits.Labels[j.LimitLabel]; ok && capN > 0 {
			n, err := s.countActiveLocked("", j.LimitLabel)
			if err != nil || n >= capN {
				return false
			}
		}
	}
	return true
}

func (s *Store) countActiveLocked(provider, label string) (int, error) {
	q := s.db.Model(&Job{}).Where("state IN ?", activeStates)
	if provider != "" {
		q = q.Where("provider = ?", provider)
	}
	if label != "" {
		q = q.Where("limit_label = ?", label)
	}
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

func (s *Store) newBootstrapLocked() (token, hash string, exp int64) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		token = fmt.Sprintf("%d", time.Now().UnixNano())
	} else {
		token = hex.EncodeToString(b[:])
	}
	hash = HashToken(token)
	exp = time.Now().Add(s.ttl).Unix()
	return token, hash, exp
}

func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func retryDelay(attempts int, base, maxDelay time.Duration) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := base
	for i := 1; i < attempts; i++ {
		if maxDelay > 0 && delay >= maxDelay {
			return maxDelay
		}
		next := delay * 2
		if next < delay {
			if maxDelay > 0 {
				return maxDelay
			}
			return delay
		}
		delay = next
	}
	if maxDelay > 0 && delay > maxDelay {
		return maxDelay
	}
	return delay
}

func (s *Store) listByStates(states ...string) ([]Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(states) == 0 {
		return nil, nil
	}
	var out []Job
	if err := s.db.Where("state IN ?", states).Order("id ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) getByJobIDLocked(jobID int64) (*Job, error) {
	var job Job
	err := s.db.Where("job_id = ?", jobID).First(&job).Error
	return finishGet(&job, err)
}

func (s *Store) getByInstanceIDLocked(id string) (*Job, error) {
	var job Job
	err := s.db.Where("instance_id = ? AND state != ?", id, StateDestroyed).Order("id DESC").First(&job).Error
	return finishGet(&job, err)
}

func (s *Store) getByIDLocked(id int64) (*Job, error) {
	var job Job
	err := s.db.First(&job, id).Error
	return finishGet(&job, err)
}

func (s *Store) getByBootstrapHashLocked(hash string) (*Job, error) {
	var job Job
	err := s.db.Where("bootstrap_token_hash = ?", hash).First(&job).Error
	return finishGet(&job, err)
}

func finishGet(job *Job, err error) (*Job, error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return job, nil
}

func isUnique(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}
