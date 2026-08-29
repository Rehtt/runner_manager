package gitea

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

func VerifySignature(secret string, body []byte, giteaSig, hubSig string) error {
	if secret == "" {
		return fmt.Errorf("webhook secret is not configured")
	}
	expected := hmacSHA256Hex(secret, body)
	if giteaSig != "" {
		if hmacEqualHex(expected, giteaSig) {
			return nil
		}
		return fmt.Errorf("invalid signature")
	}
	if strings.HasPrefix(hubSig, "sha256=") {
		if hmacEqualHex(expected, strings.TrimPrefix(hubSig, "sha256=")) {
			return nil
		}
		return fmt.Errorf("invalid signature")
	}
	return fmt.Errorf("missing signature")
}

func hmacSHA256Hex(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func hmacEqualHex(expected, got string) bool {
	a, err1 := hex.DecodeString(expected)
	b, err2 := hex.DecodeString(got)
	if err1 != nil || err2 != nil {
		return hmac.Equal([]byte(strings.ToLower(expected)), []byte(strings.ToLower(got)))
	}
	return hmac.Equal(a, b)
}

type WorkflowJobEvent struct {
	Action      string      `json:"action"`
	WorkflowJob WorkflowJob `json:"workflow_job"`
}

type WorkflowJob struct {
	ID         int64     `json:"id"`
	Labels     JobLabels `json:"labels"`
	RunnerName string    `json:"runner_name"`
}

type JobLabels []string

func (l *JobLabels) UnmarshalJSON(data []byte) error {
	var names []string
	if err := json.Unmarshal(data, &names); err == nil {
		*l = names
		return nil
	}
	var objs []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &objs); err != nil {
		return err
	}
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		if o.Name != "" {
			out = append(out, o.Name)
		}
	}
	*l = out
	return nil
}

func ParseWorkflowJob(body []byte) (WorkflowJobEvent, error) {
	var ev WorkflowJobEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return ev, fmt.Errorf("parse workflow_job: %w", err)
	}
	return ev, nil
}

func JobMatchesLabels(jobLabels, configured []string) bool {
	want := make(map[string]struct{}, len(configured)*2)
	for _, c := range configured {
		want[c] = struct{}{}
		want[bare(c)] = struct{}{}
	}
	for _, j := range jobLabels {
		if _, ok := want[j]; ok {
			return true
		}
		if _, ok := want[bare(j)]; ok {
			return true
		}
	}
	return false
}

func LimitLabel(jobLabels, configured []string, overrides map[string]struct{}) string {
	if hit := FirstOverrideLabel(jobLabels, overrides); hit != "" {
		return hit
	}
	want := make(map[string]struct{}, len(configured)*2)
	for _, c := range configured {
		want[c] = struct{}{}
		want[bare(c)] = struct{}{}
	}
	for _, j := range jobLabels {
		if _, ok := want[j]; ok {
			return bare(j)
		}
		b := bare(j)
		if _, ok := want[b]; ok {
			return b
		}
	}
	return ""
}

func FirstOverrideLabel(jobLabels []string, overrides map[string]struct{}) string {
	for _, j := range jobLabels {
		if _, ok := overrides[j]; ok {
			return j
		}
		b := bare(j)
		if _, ok := overrides[b]; ok {
			return b
		}
	}
	return ""
}

func bare(label string) string {
	if i := strings.IndexByte(label, ':'); i >= 0 {
		return label[:i]
	}
	return label
}
