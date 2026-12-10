#!/usr/bin/env bash
# One-time cutover script: copies current user profile pictures from EOS 3.x
# (https://eosapi.eoxvantage.com/user/profile/username/<username>) into a Taruvi
# Mattermost installation so Mattermost S3 matches what old EOX chat displayed.
#
# - Real EOS photos (PNG/JPEG/GIF/WebP) are uploaded via POST /api/v4/users/{id}/image.
# - Users with no EOS photo (EOS default image) whose Mattermost account still has an
#   older photo (last_picture_update > 0) are reset via DELETE /api/v4/users/{id}/image.
# - Read-only against EOS 3.x; creates one ephemeral PAT inside the target pod and
#   revokes it on exit.
#
# WARNING: Run ONCE at cutover (after the DB switch), NOT after go-live. Once users
# manage profile pictures inside Taruvi Chat, re-running this overwrites new uploads.
#
# Needs: local mode (ServiceSettings.EnableLocalMode=true), EnableUserAccessTokens=true,
# kubectl access, and python3 locally.
#
# Usage:
#   deploy/eox-parity/sync-profile-pictures.sh mattermost-staging|mattermost-production [--dry-run] [--context <ctx>] [--admin <username>]
set -euo pipefail

usage() {
  echo "usage: $0 mattermost-staging|mattermost-production [--dry-run] [--context <kube-context>] [--admin <username>]" >&2
  exit 1
}

[ $# -ge 1 ] || usage
installation="$1"
shift

case "$installation" in
  mattermost-staging|mattermost-production) ;;
  *) usage ;;
esac

dry_run=0
kube_context=""
admin_user="chatadmin"

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) dry_run=1; shift ;;
    --context) kube_context="${2:?missing value for --context}"; shift 2 ;;
    --admin) admin_user="${2:?missing value for --admin}"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "unknown option: $1" >&2; usage ;;
  esac
done

namespace=mattermost
kargs=(-n "$namespace")
[ -n "$kube_context" ] && kargs=(--context "$kube_context" "${kargs[@]}")

pod="$(kubectl "${kargs[@]}" get pod -l "installation.mattermost.com/installation=$installation" -o jsonpath='{.items[0].metadata.name}')"
if [ -z "$pod" ]; then
  echo "error: no pod found for installation=$installation in namespace=$namespace" >&2
  exit 1
fi

mm() { kubectl "${kargs[@]}" exec "$pod" -c mattermost -- /mattermost/bin/mmctl --local "$@"; }

site_url="$(mm config get ServiceSettings.SiteURL | tr -d '"[:space:]')"
s3_bucket="$(mm config get FileSettings.AmazonS3Bucket | tr -d '"[:space:]')"
s3_prefix="$(mm config get FileSettings.AmazonS3PathPrefix | tr -d '"[:space:]')"
pat_enabled="$(mm config get ServiceSettings.EnableUserAccessTokens | tr -d '"[:space:]')"

echo "Target pod:  $pod"
echo "SiteURL:     $site_url"
echo "S3 target:   s3://$s3_bucket/${s3_prefix:+$s3_prefix/}users/<id>/profile.png"
echo "Mode:        $([ "$dry_run" = "1" ] && echo "DRY RUN (no writes)" || echo "LIVE SYNC (full parity)")"

if [ "$dry_run" = "0" ] && [ "$pat_enabled" != "true" ]; then
  echo "error: ServiceSettings.EnableUserAccessTokens must be true on $installation" >&2
  exit 1
fi

if [ "$dry_run" = "0" ] && [ "$installation" = "mattermost-production" ]; then
  echo
  echo "WARNING: This will overwrite profile pictures on PRODUCTION ($site_url)."
  printf "Type 'sync-prod' to continue: "
  read -r confirm
  if [ "$confirm" != "sync-prod" ]; then
    echo "Aborted."
    exit 1
  fi
fi

# Fetch active non-bot users from the target Mattermost instance
user_rows="$(mm user list --all --json | python3 -c '
import json, sys
for u in json.load(sys.stdin):
    if not u.get("delete_at") and not u.get("is_bot"):
        print(u["id"], u["username"], u.get("last_picture_update") or 0, sep="\t")
')"
total_users="$(printf "%s\n" "$user_rows" | sed '/^$/d' | wc -l | tr -d ' ')"
echo "Active non-bot users: $total_users"

POD_SCRIPT='
set -eu
DRY_RUN="$1"
ADMIN_USER="$2"
DEFAULT_SHA="a50f544c0176611003d03c176c82e7558534d88a13e4d753727be251f62f099e"
TMPF="/tmp/eos_sync_pic.$$"
RESF="/tmp/eos_sync_res.$$"
TOK_ID=""
TOK_VAL=""

cleanup() {
  rm -f "$TMPF" "$RESF"
  if [ -n "$TOK_ID" ]; then
    /mattermost/bin/mmctl --local token revoke "$TOK_ID" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

if [ "$DRY_RUN" = "0" ]; then
  OUT=$(/mattermost/bin/mmctl --local token generate "$ADMIN_USER" "tmp-profile-sync" --json)
  TOK_ID=$(printf "%s" "$OUT" | sed -n "s/.*\"id\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" | head -1)
  TOK_VAL=$(printf "%s" "$OUT" | sed -n "s/.*\"token\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" | head -1)
  if [ -z "$TOK_ID" ] || [ -z "$TOK_VAL" ]; then
    echo "error: failed to generate ephemeral PAT for $ADMIN_USER" >&2
    exit 3
  fi
  echo "Created ephemeral PAT (id=$TOK_ID); will revoke on exit."
fi

uploaded_missing=0
uploaded_existing=0
reset_old=0
unchanged_blank=0
skipped_http=0
failed_mm=0
processed=0

while IFS="	" read -r uid uname lpu; do
  [ -z "$uid" ] && continue
  processed=$((processed + 1))

  code=$(curl -sS --max-time 10 -o "$TMPF" -w "%{http_code}" "https://eosapi.eoxvantage.com/user/profile/username/$uname" 2>/dev/null || echo "000")
  if [ "$code" != "200" ] || [ ! -s "$TMPF" ]; then
    skipped_http=$((skipped_http + 1))
    echo "SKIP_EOS	$uname	http=$code"
    continue
  fi

  sha=$(sha256sum "$TMPF" | cut -d" " -f1)
  magic=$(perl -e '\''open my $f, "<:raw", $ARGV[0]; read $f, my $b, 12; print unpack("H*", $b)'\'' "$TMPF")

  is_real=0
  is_blank=0
  if [ "$sha" = "$DEFAULT_SHA" ]; then
    is_blank=1
  elif printf "%s" "$magic" | grep -qE "^(3c|efbbbf3c)"; then
    is_blank=1
  elif printf "%s" "$magic" | grep -qE "^(89504e470d0a1a0a|ffd8ff|47494638|52494646........57454250)"; then
    is_real=1
  else
    skipped_http=$((skipped_http + 1))
    echo "SKIP_UNKNOWN	$uname	magic=$magic"
    continue
  fi

  if [ "$is_real" = "1" ]; then
    if [ "$DRY_RUN" = "1" ]; then
      if [ "$lpu" -gt 0 ] 2>/dev/null; then
        uploaded_existing=$((uploaded_existing + 1))
      else
        uploaded_missing=$((uploaded_missing + 1))
      fi
    else
      mcode=$(curl -sS --max-time 15 -H "Authorization: Bearer $TOK_VAL" -o "$RESF" -w "%{http_code}" -X POST -F "image=@$TMPF" "http://127.0.0.1:8065/api/v4/users/$uid/image" 2>/dev/null || echo "000")
      if [ "$mcode" = "200" ]; then
        if [ "$lpu" -gt 0 ] 2>/dev/null; then
          uploaded_existing=$((uploaded_existing + 1))
        else
          uploaded_missing=$((uploaded_missing + 1))
        fi
      else
        failed_mm=$((failed_mm + 1))
        echo "FAIL_POST	$uname	http=$mcode	$(head -c 160 "$RESF")"
      fi
    fi
  elif [ "$is_blank" = "1" ]; then
    if [ "$lpu" -gt 0 ] 2>/dev/null; then
      if [ "$DRY_RUN" = "1" ]; then
        reset_old=$((reset_old + 1))
      else
        mcode=$(curl -sS --max-time 15 -H "Authorization: Bearer $TOK_VAL" -o "$RESF" -w "%{http_code}" -X DELETE "http://127.0.0.1:8065/api/v4/users/$uid/image" 2>/dev/null || echo "000")
        if [ "$mcode" = "200" ]; then
          reset_old=$((reset_old + 1))
        else
          failed_mm=$((failed_mm + 1))
          echo "FAIL_DEL	$uname	http=$mcode	$(head -c 160 "$RESF")"
        fi
      fi
    else
      unchanged_blank=$((unchanged_blank + 1))
    fi
  fi

  if [ $((processed % 250)) -eq 0 ]; then
    echo "PROGRESS	$processed	up_new=$uploaded_missing	up_upd=$uploaded_existing	reset=$reset_old	blank=$unchanged_blank	skip=$skipped_http	fail=$failed_mm"
  fi
done

echo "DONE	processed=$processed	uploaded_missing=$uploaded_missing	uploaded_existing=$uploaded_existing	reset_old=$reset_old	unchanged_blank=$unchanged_blank	skipped_http=$skipped_http	failed_mm=$failed_mm"
'

printf "%s\n" "$user_rows" | kubectl "${kargs[@]}" exec -i "$pod" -c mattermost -- sh -c "$POD_SCRIPT" -- "$dry_run" "$admin_user"

if [ "$dry_run" = "0" ]; then
  if mm token list "$admin_user" | grep -q "tmp-profile-sync"; then
    echo "WARNING: leftover tmp-profile-sync token found for $admin_user" >&2
    exit 1
  fi
  echo "Ephemeral token verified revoked."
fi
