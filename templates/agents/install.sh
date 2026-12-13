#!/bin/sh
# Build-time only. No login, user configuration, API keys or startup installs.
# The one exception is Cursor's CLI, which installs itself the first time a
# user runs it (see below). Runs on the Debian or Ubuntu rootfs (Dockerfile.rootfs).
set -eu
: "${CODEX_VERSION:?exact Codex version required}"
: "${CLAUDE_VERSION:?exact Claude version required}"
: "${OPENCODE_VERSION:?exact OpenCode version required}"
: "${OPENCLAW_VERSION:?exact OpenClaw version required}"
for version in "$CODEX_VERSION" "$CLAUDE_VERSION" "$OPENCODE_VERSION" "$OPENCLAW_VERSION"; do
  case "$version" in
    ''|*[!0-9.]*|.*|*.) echo 'agent versions must be numeric release versions' >&2; exit 1 ;;
  esac
done

# Fail instead of producing an image with unsupported Node or missing agents.
# OpenClaw needs Node 24.22.1 or later.
node -e 'const [a, b, c] = process.versions.node.split(".").map(Number);
  if (a < 24 || (a === 24 && (b < 22 || (b === 22 && c < 1)))) process.exit(1)'
# npm 11 (Node 24) runs no package's install scripts unless allowed by name;
# these are the agents' and their dependencies' (native binaries, OpenClaw's
# bundled plugins). npm warns, naming any it skipped, if a version adds one.
# npm writes the details of a failure only to its log: show them in the build.
if ! npm install --global --prefix /opt/spawn/agents --no-audit --no-fund \
  --allow-scripts=@anthropic-ai/claude-code,opencode-ai,openclaw,@google/genai,esbuild,koffi,protobufjs \
  "@openai/codex@$CODEX_VERSION" \
  "@anthropic-ai/claude-code@$CLAUDE_VERSION" \
  "opencode-ai@$OPENCODE_VERSION" \
  "openclaw@$OPENCLAW_VERSION"; then
  tail -n 40 "$(ls -t /root/.npm/_logs/*-debug-0.log | head -n 1)" >&2 || true
  exit 1
fi

# Docker ENV is not inherited when its filesystem becomes a microVM disk.
# These wrappers carry the required settings into the actual guest process.
mkdir -p /usr/local/bin /etc/spawn
printf '%s\n' '#!/bin/sh' 'exec /opt/spawn/agents/bin/codex "$@"' > /usr/local/bin/codex
# Sandbox commands run as root inside the microVM. Claude Code refuses
# --dangerously-skip-permissions as root unless told it is in a sandbox; the
# microVM is that sandbox.
printf '%s\n' '#!/bin/sh' 'export DISABLE_AUTOUPDATER=1 USE_BUILTIN_RIPGREP=0 IS_SANDBOX=1' \
  'exec /opt/spawn/agents/bin/claude "$@"' > /usr/local/bin/claude
printf '%s\n' '#!/bin/sh' 'exec /opt/spawn/agents/bin/opencode "$@"' > /usr/local/bin/opencode
printf '%s\n' '#!/bin/sh' 'exec /opt/spawn/agents/bin/openclaw "$@"' > /usr/local/bin/openclaw
chmod 0755 /usr/local/bin/codex /usr/local/bin/claude /usr/local/bin/opencode /usr/local/bin/openclaw
codex --version
claude --version
opencode --version
openclaw --version
# OpenClaw keeps its config and gateway token in ~/.openclaw. --version writes
# none, but make sure no sandbox inherits one from the image: each makes its
# own on first run.
rm -rf /root/.openclaw

# Cursor's CLI (`agent`, formerly `cursor-agent`) installs itself on first use
# with Cursor's own installer: it is ~185 MB and Cursor's to distribute, so it
# isn't in the image. It lands in ~/.local on the sandbox's disk and stays
# there across pause and resume. Progress goes to stderr, so the first
# `agent -p ...` still prints only the answer on stdout.
cat > /usr/local/bin/cursor-agent <<'EOF'
#!/bin/sh
bin="$HOME/.local/bin/cursor-agent"
if [ ! -x "$bin" ]; then
  echo "Installing Cursor CLI (first run only, needs internet)..." >&2
  if ! curl -fsSL https://cursor.com/install | bash >&2 || [ ! -x "$bin" ]; then
    echo "Cursor CLI could not be installed. Does this sandbox have internet?" >&2
    exit 1
  fi
fi
exec "$bin" "$@"
EOF
chmod 0755 /usr/local/bin/cursor-agent
ln -sf cursor-agent /usr/local/bin/agent

# procps (Debian's and Ubuntu's) provides the ps Codex needs: it starts a background
# app-server and checks on it with `ps -p PID -o stat= -o lstart=` (BusyBox's
# ps has neither option). Fail the build if ps can't answer that question.
ps -p 1 -o stat= -o lstart= >/dev/null

# ripgrep: Claude Code runs with USE_BUILTIN_RIPGREP=0 (see its wrapper).
# Persistent agent sessions: the spawn CLI runs the agent inside tmux, so the
# user can close their terminal while it works and reattach later. This config
# keeps tmux out of the way: no status bar and no prefix key, so every key goes
# to the agent. Installed here, not in Dockerfile.rootfs, so that changing it
# never rebuilds and rolls out the base rootfs (deploy.yml's rootfs filter).
apt-get update
apt-get install -y --no-install-recommends ripgrep tmux
rm -rf /var/lib/apt/lists/*
rg --version
cat > /etc/spawn/tmux.conf <<'EOF'
# /etc/spawn/tmux.conf: the spawn CLI's persistent agent session.
# The user detaches by closing their terminal; tmux itself stays invisible.

# No prefix key: C-b and every other key go to the agent.
set -g prefix None
set -g prefix2 None
unbind-key C-b

set -g status off
set -s escape-time 0
set -g history-limit 50000
set -g remain-on-exit off

# Keys: send modified keys (Shift+Enter and friends) as extended keys.
set -s extended-keys always
set -as terminal-features ',*:extkeys:RGB:clipboard'

# Colour: tmux's own terminal type inside, true colour to the outer terminal.
set -g default-terminal tmux-256color
set -as terminal-overrides ',*:Tc'

# Mouse events go to the agent when it asks for them; focus events, the
# clipboard (OSC 52) and other escape sequences reach the user's terminal.
set -g mouse on
set -s focus-events on
set -s set-clipboard on
set -g allow-passthrough on
EOF
chmod 0644 /etc/spawn/tmux.conf
tmux -V
# source-file exits non-zero on any config error. The server has no sessions,
# so it exits by itself afterwards.
tmux -f /dev/null -L spawn-build start-server \; source-file /etc/spawn/tmux.conf
# Agent state lives in the default homes (/root/.claude, /root/.claude.json,
# /root/.codex, /root/.openclaw) on the sandbox's writable disk, so it survives
# pause/resume. Projects go in /workspace. No credentials are baked in: callers
# pass ANTHROPIC_API_KEY / OPENAI_API_KEY as sandbox env at create time.
mkdir -p /workspace /root/.claude /root/.codex
printf '{"image":"agents","version":1,"codex":"%s","claude":"%s","opencode":"%s","openclaw":"%s","cursor":"first-use"}\n' \
  "$CODEX_VERSION" "$CLAUDE_VERSION" "$OPENCODE_VERSION" "$OPENCLAW_VERSION" > /etc/spawn/agents.json
npm cache clean --force
