#!/usr/bin/env bash
# =============================================================================
# One-task canary for a release whose task definition was registered with
#   bash deploy/deploy.sh --register-only
#
# THERE IS NO API-ONLY / WORKERS-OFF MODE in cmd/server (every worker starts
# under `if dbReachable {` after the DB ping; no env or flag disables them).
# So the canary task is a FULL fleet member: it runs every worker, its send
# workers claim queue rows (FOR UPDATE SKIP LOCKED) and it SENDS MAIL alongside
# the old tasks — exactly the mixed-version window of a normal rolling deploy
# (ignite-service: desired 2, maxPercent 200). It is NOT attached to the load
# balancer, so no API traffic reaches it except what this script sends through
# ECS exec. Abort at any point = `stop`; the service is never touched.
#
# Usage:
#   canary_run_task.sh start <task-def-arn> [count=1]   # count=2 = concurrent-start migration test
#   canary_run_task.sh migrations <task-id>             # startup schema lines from CloudWatch
#   canary_run_task.sh reads <task-id>                  # /health block + every new GET
#   canary_run_task.sh writes <task-id> <offer-id>      # set+revert one offer policy, touch_cap live refused
#   canary_run_task.sh skips <task-id> [minutes=15]     # offer skip/hold reasons, canary vs old tasks
#   canary_run_task.sh stop <task-id>                   # abort
#
# Credentials never leave the container: the admin key is read from the
# task's own ADMIN_API_KEY inside `sh -c '...'`.
# =============================================================================
set -euo pipefail
CL=apex-cluster
SVC=ignite-service
LG=/ecs/ignite-upside-down
CT=ignite-server
ORG=00000000-0000-0000-0000-000000000001
export AWS_PROFILE="${AWS_PROFILE:-jamesventure}" AWS_REGION=us-west-2

exec_in() { # exec_in <task-id> <shell snippet run inside the container>
  # The snippet travels base64-encoded so no quoting survives two shells and
  # SSM; $DATABASE_URL / $ADMIN_API_KEY expand INSIDE the container only.
  local b64
  b64="$(printf '%s' "$2" | base64 | tr -d '\n')"
  aws ecs execute-command --cluster "$CL" --task "$1" --container "$CT" --interactive \
    --command "sh -c \"echo $b64 | base64 -d | sh\"" 2>&1 | sed '/Starting session\|Exiting session\|SessionId/d'
}

case "${1:-}" in
start)
  TD="$2"; N="${3:-1}"
  NET="$(aws ecs describe-services --cluster "$CL" --services "$SVC" \
    --query 'services[0].networkConfiguration' --output json)"
  aws ecs run-task --cluster "$CL" --launch-type FARGATE --task-definition "$TD" --count "$N" \
    --enable-execute-command --started-by "canary-$(date +%Y%m%d%H%M)" \
    --network-configuration "$NET" --query 'tasks[].taskArn' --output text
  echo "Not in target group ignite-tg. Wait for RUNNING + 'listening' in the log, then run 'migrations'."
  ;;
migrations)
  T="$2"
  aws logs filter-log-events --log-group-name "$LG" --log-stream-names "ecs/$CT/$T" \
    --filter-pattern '?SendPathSchema ?StartupMigration' --query 'events[].message' --output text | tr '\t' '\n' |
    grep -E 'SendPathSchema|StartupMigration\] (Complete|.*(TIMEOUT|ERROR))|offer_suppression|optizmo_match|repush_unpark|segment_grid_hold|seg_grid_ledger_hold|touch_cap|seslane_subject_ab' || true
  echo "--- PASS = no 'CRITICAL', no TIMEOUT/ERROR on the names above, one 'Complete:' line."
  exec_in "$T" 'psql "$DATABASE_URL" -Atc "SELECT c, to_regclass(c) IS NOT NULL FROM unnest(ARRAY[
      '"'"'mailing_offer_suppression_policy'"'"','"'"'mailing_offer_suppression_domains'"'"','"'"'mailing_optizmo_match_progress'"'"',
      '"'"'partner_repush_unpark_policy'"'"','"'"'partner_repush_unpark_daily'"'"']) c"; psql "$DATABASE_URL" -Atc "SELECT lane, mode FROM agent_lane_modes WHERE lane IN ('"'"'offer_suppression_gate'"'"','"'"'touch_cap'"'"','"'"'repush_unpark'"'"','"'"'segment_grid_hold_apply_adds'"'"','"'"'seslane_subject_ab'"'"') ORDER BY 1"'
  ;;
reads)
  T="$2"
  exec_in "$T" 'H="X-Organization-ID: '"$ORG"'"; B=http://localhost:8080;
    wget -qO- $B/health | head -c 20000 | tr , "\n" | grep -E "git_sha|build_sha|enforce_fallback_to_report|mode_unknown|held|db_check_errors" | head -20;
    echo; echo "--- modes"; wget -qO- --header="$H" $B/api/mailing/agents/modes | head -c 4000;
    echo; echo "--- offer policy (next Denver day)"; wget -qO- --header="$H" $B/api/mailing/agents/offer-suppression/policy | head -c 4000;
    echo; echo "--- repush un-park bound"; wget -qO- --header="$H" $B/api/mailing/agents/repush-unpark/policy'
  ;;
writes)
  T="$2"; OFFER="$3"
  # LIVE WRITES (audited): offer policy report -> report with max age -> report (no age). Mode stays report, so no
  # send changes; touch_cap live must answer 409 and write nothing.
  exec_in "$T" 'H="X-Organization-ID: '"$ORG"'"; K="X-Admin-Key: $ADMIN_API_KEY"; B=http://localhost:8080/api/mailing/agents;
    echo "--- set"; wget -qO- --content-on-error --method=PUT --header="$H" --header="$K" --header="Content-Type: application/json" \
      --body-data="{\"mode\":\"report\",\"max_age_hours\":48,\"by\":\"release-canary\",\"reason\":\"canary write check\"}" $B/offer-suppression/policy/'"$OFFER"';
    echo; echo "--- revert"; wget -qO- --content-on-error --method=PUT --header="$H" --header="$K" --header="Content-Type: application/json" \
      --body-data="{\"mode\":\"report\",\"max_age_hours\":null,\"by\":\"release-canary\",\"reason\":\"canary revert\"}" $B/offer-suppression/policy/'"$OFFER"';
    echo; echo "--- touch_cap live (want 409)"; wget -S -qO- --content-on-error --method=PUT --header="$H" --header="$K" --header="Content-Type: application/json" \
      --body-data="{\"mode\":\"live\",\"by\":\"release-canary\",\"reason\":\"must be refused\"}" $B/modes/touch_cap 2>&1 | grep -E "HTTP/|not atomic"'
  ;;
skips)
  T="$2"; M="${3:-15}"
  echo "--- canary $T: /health.offer_suppression.send_worker.by_offer (worst loss first)"
  exec_in "$T" 'wget -qO- http://localhost:8080/health | tr "{" "\n" | grep -E "offer_id|loss_share" | head -40'
  # Old tasks (eca6655) have no per-offer block and log no per-item skip. Their only offer reason is
  # "offer_suppressed"; every other reason below can only come from a new-build task.
  echo "--- queue rows touched in the last $M min by offer reason (read-only; old build writes only offer_suppressed)"
  exec_in "$T" 'psql "$DATABASE_URL" -Atc "SELECT error_message, status, count(*) FROM mailing_campaign_queue
      WHERE last_attempt_at > now() - interval '"'"''"$M"' minutes'"'"' AND status IN ('"'"'skipped'"'"','"'"'queued'"'"')
        AND (error_message LIKE '"'"'offer_%'"'"' OR error_message LIKE '"'"'held: offer_%'"'"')
      GROUP BY 1, 2 ORDER BY 3 DESC"'
  ;;
stop)
  aws ecs stop-task --cluster "$CL" --task "$2" --reason "release canary aborted" --query 'task.lastStatus' --output text
  ;;
*)
  sed -n '3,25p' "$0"; exit 1 ;;
esac
