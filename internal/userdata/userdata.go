package userdata

import (
	"fmt"
	"strings"
)

const DefaultRunnerDownloadURL = "https://dl.gitea.com/act_runner/0.2.13/act_runner-0.2.13-linux-amd64"

type Params struct {
	Mode        string
	GiteaURL    string
	Token       string
	Labels      []string
	DownloadURL string
}

func Render(p Params) (string, error) {
	return render(p, instanceIDSnippetTencent(), true)
}

func RenderRunPod(p Params) (string, error) {
	return render(p, instanceIDSnippetRunpod(), false)
}

func render(p Params, idSnippet string, installDocker bool) (string, error) {
	if p.GiteaURL == "" || p.Token == "" {
		return "", fmt.Errorf("gitea url and token are required")
	}
	download := p.DownloadURL
	if download == "" {
		download = DefaultRunnerDownloadURL
	}
	labels := strings.Join(p.Labels, ",")
	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	b.WriteString("set -eu\n")
	b.WriteString("exec > /var/log/runner-manager-init.log 2>&1\n")
	b.WriteString(idSnippet)
	if p.Mode == "cloud_init" {
		b.WriteString(cloudInitInstallSnippet(download, installDocker))
	}
	b.WriteString(registerSnippet(p.GiteaURL, p.Token, labels))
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

func registerSnippet(instanceURL, token, labels string) string {
	return fmt.Sprintf(`
BIN=""
if command -v gitea-runner >/dev/null 2>&1; then
  BIN=$(command -v gitea-runner)
elif command -v act_runner >/dev/null 2>&1; then
  BIN=$(command -v act_runner)
else
  echo "runner binary not found (gitea-runner / act_runner)"
  exit 1
fi
"$BIN" register --no-interactive --ephemeral \
  --instance %s \
  --token %s \
  --name "$INSTANCE_ID" \
  --labels %s
"$BIN" daemon
`, shellQuote(instanceURL), shellQuote(token), shellQuote(labels))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
