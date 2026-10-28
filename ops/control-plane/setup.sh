#!/usr/bin/env bash
# One-time setup for the VPS that runs the Compose control-plane stack.
set -euo pipefail

if [ "$(id -u)" -ne 0 ]; then
	echo "run as root: sudo RUNNER_USER=<github-runner-user> bash $0" >&2
	exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_DIR=/opt/renderops
DEPLOY_GROUP=renderops-deploy
RUNNER_USER="${RUNNER_USER:-${SUDO_USER:-}}"
# STACK=aws: RDS instead of the Postgres container (so no local backup timer;
# RDS keeps its own backups) and Caddy behind the ALB.
STACK="${STACK:-azure}"
case "$STACK" in
azure)
	COMPOSE_SOURCE=docker-compose.yml
	CADDYFILE_SOURCE=Caddyfile
	ENV_EXAMPLE=.env.example
	;;
aws)
	COMPOSE_SOURCE=docker-compose.aws.yml
	CADDYFILE_SOURCE=Caddyfile.aws
	ENV_EXAMPLE=.env.aws.example
	;;
*)
	echo "STACK must be azure or aws" >&2
	exit 1
	;;
esac

if [ -z "$RUNNER_USER" ] || ! id "$RUNNER_USER" >/dev/null 2>&1; then
	echo "RUNNER_USER must name the existing GitHub runner account" >&2
	exit 1
fi
if ! command -v docker >/dev/null 2>&1 || ! docker compose version >/dev/null 2>&1; then
	echo "Docker Engine with the Compose plugin must be installed first" >&2
	exit 1
fi

getent group "$DEPLOY_GROUP" >/dev/null || groupadd --system "$DEPLOY_GROUP"
usermod -aG "$DEPLOY_GROUP" "$RUNNER_USER"
if getent group docker >/dev/null; then
	usermod -aG docker "$RUNNER_USER"
fi

install -d -o root -g "$DEPLOY_GROUP" -m 0770 "$APP_DIR"
install -m 0660 -o root -g "$DEPLOY_GROUP" "$SCRIPT_DIR/$COMPOSE_SOURCE" "$APP_DIR/docker-compose.yml"
install -m 0660 -o root -g "$DEPLOY_GROUP" "$SCRIPT_DIR/$CADDYFILE_SOURCE" "$APP_DIR/Caddyfile"
if [ "$STACK" = aws ]; then
	# Public CA certificates, readable by the containers' non-root users.
	install -m 0644 -o root -g "$DEPLOY_GROUP" "$SCRIPT_DIR/../aws/rds-ca-us-east-1.crt" "$APP_DIR/rds-ca.pem"
fi

if [ ! -f "$APP_DIR/.env" ]; then
	install -m 0640 -o root -g "$DEPLOY_GROUP" "$SCRIPT_DIR/$ENV_EXAMPLE" "$APP_DIR/.env"
	echo "created $APP_DIR/.env; fill in every required secret before deployment"
else
	chown root:"$DEPLOY_GROUP" "$APP_DIR/.env"
	chmod 0640 "$APP_DIR/.env"
	echo "preserved existing $APP_DIR/.env"
fi

if [ "$STACK" = azure ]; then
	install -d -o root -g "$DEPLOY_GROUP" -m 0770 "$APP_DIR/backups/daily"
	install -m 0750 -o root -g "$DEPLOY_GROUP" "$SCRIPT_DIR/backup/backup.sh" "$APP_DIR/backup.sh"
	install -m 0644 "$SCRIPT_DIR/backup/renderops-backup.service" /etc/systemd/system/renderops-backup.service
	install -m 0644 "$SCRIPT_DIR/backup/renderops-backup.timer" /etc/systemd/system/renderops-backup.timer
	systemctl daemon-reload
	systemctl enable --now renderops-backup.timer
fi

echo
echo "Control-plane VPS prepared."
echo "1. Fill in $APP_DIR/.env."
echo "2. Re-login $RUNNER_USER so new group membership applies."
if [ "$STACK" = aws ]; then
	echo "3. Register the GitHub runners (setup-github-runners.sh with STACK=aws)."
	echo "4. Run the Deploy workflow with target: aws-control-plane."
else
	echo "3. Register the GitHub runner with label: control-plane."
	echo "4. Run the Deploy workflow with target: control-plane."
fi
