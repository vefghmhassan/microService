package orchestrator

import (
	"context"
	"errors"
	"strings"
	"time"

	"microserver/internal/services/sshx"
)

// Inspect the standard installer layout before touching files. The upstream
// uninstaller can purge PostgreSQL, so reset only the known SQLite install.
const sshInstallResultPrefix = "microserver-ssh-install:"

const inspectSSHInstallScript = `
set -eu
finish() { printf '\n%s%s\n' '` + sshInstallResultPrefix + `' "$1"; exit 0; }
[ "$(id -u)" = 0 ] || finish root-required
. /etc/os-release
case "${ID:-}" in ubuntu|debian) ;; *) finish unsupported-os ;; esac
[ -d /run/systemd/system ] || finish unsupported-os

for runtime in docker podman; do
	if command -v "$runtime" >/dev/null 2>&1; then
		containers=$("$runtime" ps -a --format '{{.Image}} {{.Names}}' 2>/dev/null) || finish unknown-containers
		if printf '%s\n' "$containers" | grep -Eiq '3x[-_]?ui'; then finish container-install; fi
	fi
done

unit=/etc/systemd/system/x-ui.service
dropin="$unit.d/10-xui-sandbox.conf"
load_state=$(systemctl show x-ui.service -p LoadState --value 2>/dev/null || true)
case "$load_state" in
	loaded)
		[ "$(systemctl show x-ui.service -p FragmentPath --value)" = "$unit" ] || finish service-layout
		exec_start=$(systemctl show x-ui.service -p ExecStart --value)
		case "$exec_start" in *'argv[]=/usr/local/x-ui/x-ui ;'*) ;; *) finish service-layout ;; esac ;;
	not-found) [ ! -e "$unit" ] || finish service-layout ;;
	*) finish service-layout ;;
esac

mounts=$(findmnt -rn -o TARGET)
if printf '%s\n' "$mounts" | grep -Eq '^(/etc/x-ui|/usr/local/x-ui|/var/log/x-ui)(/|$)'; then finish filesystem-layout; fi
for path in /usr/local/x-ui /etc/x-ui /var/log/x-ui /usr/bin/x-ui /etc/default/x-ui "$unit" "$unit.d" "$dropin"; do
	[ ! -L "$path" ] || finish filesystem-layout
	if [ -e "$path" ] && mountpoint -q "$path"; then finish filesystem-layout; fi
done
for config in "$unit.d"/*; do
	[ ! -e "$config" ] || [ "$config" = "$dropin" ] || finish service-layout
done
case "$(command -v x-ui || true)" in ""|/usr/bin/x-ui|/bin/x-ui) ;; *) finish filesystem-layout ;; esac

for config in /etc/default/x-ui /etc/x-ui/install-result.env "$unit" "$dropin"; do
	[ -f "$config" ] || continue
	settings=$(grep -Ev '^[[:space:]]*(#|$)' "$config" || true)
	if printf '%s\n' "$settings" | grep -Eiq 'XUI_DB_DSN[[:space:]]*='; then finish postgres-install; fi
	if printf '%s\n' "$settings" | grep -Ei 'XUI_DB_TYPE[[:space:]]*=' |
		grep -Eiv "XUI_DB_TYPE[[:space:]]*=[[:space:]]*['\"]?sqlite['\"]?[[:space:]]*$" >/dev/null; then finish postgres-install; fi
	if printf '%s\n' "$settings" | grep -Ei 'XUI_(DB|MAIN|BIN|LOG)_FOLDER[[:space:]]*=' |
		grep -Eiv "(XUI_DB_FOLDER=/etc/x-ui|XUI_MAIN_FOLDER=/usr/local/x-ui|XUI_BIN_FOLDER=(bin|/usr/local/x-ui/bin)|XUI_LOG_FOLDER=/var/log/x-ui)['\"]?[[:space:]]*$" >/dev/null; then finish config-layout; fi
	if grep -E '^[[:space:]]*EnvironmentFile=' "$config" |
		grep -Ev '^ *EnvironmentFile=-?/etc/default/x-ui[[:space:]]*$' >/dev/null; then finish config-layout; fi
done
`

func sshInstallationResult(out string, err error) error {
	if err != nil {
		return errors.New("بررسی یا پاک‌سازی 3x-ui ناموفق بود. دسترسی SSH و سرویس x-ui را بررسی کنید")
	}
	// SSH combines stdout and stderr, so read the result marker separately
	// from messages printed by systemctl.
	var result string
	var found bool
	for line := range strings.Lines(out) {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), sshInstallResultPrefix)
		if !ok {
			continue
		}
		if found {
			return errors.New("پاسخ بررسی نصب قبلی 3x-ui نامعتبر است")
		}
		result, found = value, true
	}
	if !found {
		return errors.New("نتیجهٔ بررسی یا پاک‌سازی نصب قبلی 3x-ui از SSH دریافت نشد")
	}
	switch result {
	case "ready":
		return nil
	case "root-required":
		return errSSHRootRequired
	case "unsupported-os":
		return errors.New("نصب مستقیم به Ubuntu یا Debian با systemd نیاز دارد")
	case "container-install":
		return errors.New("3x-ui در کانتینر نصب شده است")
	case "unknown-containers":
		return errors.New("بررسی نصب کانتینری 3x-ui ممکن نبود")
	case "cleanup-error":
		return errors.New("بعضی فایل‌های نصب قبلی 3x-ui پاک نشدند")
	case "postgres-install":
		return errors.New("نصب قبلی 3x-ui از PostgreSQL استفاده می‌کند")
	case "service-layout":
		return errors.New("سرویس x-ui مسیر، فرمان اجرا یا تنظیمات systemd سفارشی دارد")
	case "filesystem-layout":
		return errors.New("نصب قبلی 3x-ui مسیر سفارشی، پیوند نمادین یا نقطهٔ mount دارد")
	case "config-layout":
		return errors.New("نصب قبلی 3x-ui مسیر داده یا فایل تنظیمات سفارشی دارد")
	default:
		return errors.New("پاسخ بررسی نصب قبلی 3x-ui نامعتبر است")
	}
}

func inspectSSHInstallation(ctx context.Context, remote Remote) error {
	out, err := remote.Run(ctx, "bash -c "+sshx.ShellQuote(inspectSSHInstallScript+"\nfinish ready"), nil)
	return sshInstallationResult(out, err)
}

func resetSSHInstallation(ctx context.Context, remote Remote) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	const reset = `
if [ "$load_state" = loaded ]; then
	systemctl stop x-ui.service
	if [ -f "$unit" ]; then systemctl disable x-ui.service; fi
fi
rm -f -- "$unit" "$dropin"
if [ -d "$unit.d" ]; then rmdir "$unit.d"; fi
systemctl daemon-reload
rm -rf --one-file-system -- /etc/x-ui /usr/local/x-ui /var/log/x-ui
rm -f -- /usr/bin/x-ui /etc/default/x-ui
if [ -e /etc/x-ui ] || [ -e /usr/local/x-ui ] || [ -e /var/log/x-ui ]; then finish cleanup-error; fi
finish ready
`
	out, err := remote.Run(ctx, "bash -c "+sshx.ShellQuote(inspectSSHInstallScript+reset), nil)
	return sshInstallationResult(out, err)
}
