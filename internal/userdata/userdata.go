package userdata

import (
	"fmt"
	"strings"
)

const DefaultRunnerDownloadURL = "https://dl.gitea.com/act_runner/0.2.13/act_runner-0.2.13-linux-amd64"

type Params struct {
	Mode           string
	ManagerURL     string
	BootstrapToken string
	DownloadURL    string
}

func Render(p Params) (string, error) {
	return render(p, instanceIDSnippetTencent(), true)
}

func RenderRunPod(p Params) (string, error) {
	return render(p, instanceIDSnippetRunpod(), false)
}

func render(p Params, idSnippet string, installDocker bool) (string, error) {
	if p.ManagerURL == "" || p.BootstrapToken == "" {
		return "", fmt.Errorf("manager url and bootstrap token are required")
	}
	download := p.DownloadURL
	if download == "" {
		download = DefaultRunnerDownloadURL
	}
	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	b.WriteString("set -eu\n")
	b.WriteString("exec > /var/log/runner-manager-init.log 2>&1\n")
	b.WriteString("MANAGER_URL=")
	b.WriteString(shellQuote(p.ManagerURL))
	b.WriteString("\n")
	b.WriteString("BOOTSTRAP_TOKEN=")
	b.WriteString(shellQuote(p.BootstrapToken))
	b.WriteString("\n")
	b.WriteString(idSnippet)
	if p.Mode == "cloud_init" {
		b.WriteString(cloudInitInstallSnippet(download, installDocker))
	}
	b.WriteString(bootstrapAndRegisterSnippet())
	return b.String(), nil
}

func instanceIDSnippetTencent() string {
	return `
INSTANCE_ID=""
for _ in $(seq 1 30); do
  INSTANCE_ID=$(curl -sf --connect-timeout 2 http://metadata.tencentyun.com/latest/meta-data/instance-id || true)
  if [ -n "$INSTANCE_ID" ]; then
    break
  fi
  INSTANCE_ID=$(curl -sf --connect-timeout 2 http://169.254.0.23/latest/meta-data/instance-id || true)
  if [ -n "$INSTANCE_ID" ]; then
    break
  fi
  sleep 2
done
if [ -z "$INSTANCE_ID" ]; then
  echo "failed to read instance-id from metadata"
  exit 1
fi
`
}

func instanceIDSnippetRunpod() string {
	return `
INSTANCE_ID="${RUNPOD_POD_ID:-}"
if [ -z "$INSTANCE_ID" ]; then
  echo "RUNPOD_POD_ID is empty"
  exit 1
fi
`
}

func cloudInitInstallSnippet(downloadURL string, installDocker bool) string {
	var b strings.Builder
	b.WriteString("\nexport DEBIAN_FRONTEND=noninteractive\n")
	if installDocker {
		b.WriteString(`if command -v apt-get >/dev/null 2>&1; then
  apt-get update -y
  apt-get install -y ca-certificates curl docker.io
  systemctl enable --now docker || true
fi
`)
	} else {
		b.WriteString(`if command -v apt-get >/dev/null 2>&1 && ! command -v curl >/dev/null 2>&1; then
  apt-get update -y
  apt-get install -y ca-certificates curl
fi
`)
	}
	b.WriteString(fmt.Sprintf(`if ! command -v act_runner >/dev/null 2>&1 && ! command -v gitea-runner >/dev/null 2>&1; then
  curl -fsSL -o /usr/local/bin/act_runner %s
  chmod +x /usr/local/bin/act_runner
fi
`, shellQuote(downloadURL)))
	return b.String()
}

func bootstrapAndRegisterSnippet() string {
	return `
BIN=""
if command -v gitea-runner >/dev/null 2>&1; then
  BIN=$(command -v gitea-runner)
elif command -v act_runner >/dev/null 2>&1; then
  BIN=$(command -v act_runner)
else
  echo "runner binary not found (gitea-runner / act_runner)"
  exit 1
fi
set +x
BOOTSTRAP_BODY=$(printf '{"token":"%s","instance_id":"%s"}' "$BOOTSTRAP_TOKEN" "$INSTANCE_ID")
RESP=$(curl -fsS --connect-timeout 10 --max-time 60 -X POST "$MANAGER_URL/v1/bootstrap" \
  -H 'Content-Type: application/json' \
  -d "$BOOTSTRAP_BODY")
GITEA_URL=$(printf '%s' "$RESP" | sed -n 's/.*"url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
GITEA_TOKEN=$(printf '%s' "$RESP" | sed -n 's/.*"token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
GITEA_LABELS=$(printf '%s' "$RESP" | sed -n 's/.*"labels"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
unset BOOTSTRAP_TOKEN BOOTSTRAP_BODY RESP
if [ -z "$GITEA_URL" ] || [ -z "$GITEA_TOKEN" ]; then
  echo "bootstrap failed"
  exit 1
fi
"$BIN" register --no-interactive --ephemeral \
  --instance "$GITEA_URL" \
  --token "$GITEA_TOKEN" \
  --name "$INSTANCE_ID" \
  --labels "$GITEA_LABELS"
unset GITEA_TOKEN
set -eu
"$BIN" daemon
`
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
