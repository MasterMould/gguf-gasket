#!/usr/bin/env bash
set -euo pipefail

TARGET_DEFAULT_C=60
MIN_CONTROL_PWM=90
PWM_STEP_DOWN=13
PWM_STEP_UP=26
SAMPLE_SECONDS=5

usage() {
    cat <<'HELP'
Usage:
  set_gpu_fan.sh                 Open the RX 570 fan menu
  set_gpu_fan.sh --preset=quiet|workload|max
  set_gpu_fan.sh --pwm=N         Set a fixed PWM value (0–255)
  set_gpu_fan.sh --auto          Restore automatic fan control
  set_gpu_fan.sh --target-c=N    Hold a temperature target (default 60 C)
  set_gpu_fan.sh --status-json   Read current RX 570 fan telemetry
  set_gpu_fan.sh --help          Show this help

Target mode uses a 2 C hysteresis band and adjusts PWM every five seconds.
It runs until interrupted, then restores automatic fan control.
HELP
}

read_value() {
    local file=$1
    [[ -r $file ]] || return 1
    cat -- "$file"
}

fan_sudo() {
    if (( EUID == 0 )); then
        "$@"
    elif [[ ${GASKET_FAN_NONINTERACTIVE:-0} == 1 ]]; then
        sudo -n "$@"
    else
        sudo "$@"
    fi
}

fan_sudo_validate() {
    if (( EUID == 0 )); then
        return 0
    elif [[ ${GASKET_FAN_NONINTERACTIVE:-0} == 1 ]]; then
        sudo -n -v
    else
        sudo -v
    fi
}

# Select this host's Polaris RX 570 by PCI ID. Do not accidentally control the
# Ryzen iGPU or another AMD adapter if card enumeration order changes.
rx570_devices=()
for device_path in /sys/bus/pci/devices/*; do
    [[ -d $device_path ]] || continue
    [[ $(read_value "$device_path/vendor" 2>/dev/null || true) == 0x1002 ]] || continue
    [[ $(read_value "$device_path/device" 2>/dev/null || true) == 0x67df ]] || continue
    rx570_devices+=("$device_path")
done
if (( ${#rx570_devices[@]} != 1 )); then
    printf 'Expected one RX 570 (AMD 1002:67df), found %d. No fan setting changed.\n' "${#rx570_devices[@]}" >&2
    exit 1
fi

hwmon_dir=
for candidate in "${rx570_devices[0]}"/hwmon/hwmon*; do
    [[ -d $candidate && -r $candidate/temp1_input && -e $candidate/pwm1 && -e $candidate/pwm1_enable ]] || continue
    hwmon_dir=$candidate
    break
done
if [[ -z $hwmon_dir ]]; then
    printf 'RX 570 fan-control sysfs attributes are unavailable. No fan setting changed.\n' >&2
    exit 1
fi

target_c=$TARGET_DEFAULT_C
selection=
fixed_pwm_arg=
if (( $# )); then
    case $1 in
        --help|-h) usage; exit 0 ;;
        --status-json)
            temp_raw=$(read_value "$hwmon_dir/temp1_input" 2>/dev/null || printf 0)
            rpm=$(read_value "$hwmon_dir/fan1_input" 2>/dev/null || true)
            pwm=$(read_value "$hwmon_dir/pwm1" 2>/dev/null || printf 0)
            pwm_max=$(read_value "$hwmon_dir/pwm1_max" 2>/dev/null || printf 255)
            enabled=$(read_value "$hwmon_dir/pwm1_enable" 2>/dev/null || printf 0)
            [[ $temp_raw =~ ^[0-9]+$ ]] || temp_raw=0
            [[ $rpm =~ ^[0-9]+$ ]] || rpm=null
            [[ $pwm =~ ^[0-9]+$ ]] || pwm=0
            [[ $pwm_max =~ ^[1-9][0-9]*$ ]] || pwm_max=255
            [[ $enabled =~ ^[0-9]+$ ]] || enabled=0
            printf '{"available":true,"device":"AMD Radeon RX 570","pci_address":"%s","temperature_c":%d,"fan_rpm":%s,"pwm":%d,"pwm_max":%d,"pwm_enable":%d}\n' \
                "${rx570_devices[0]##*/}" "$((temp_raw / 1000))" "$rpm" "$pwm" "$pwm_max" "$enabled"
            exit 0
            ;;
        --auto) selection=6 ;;
        --preset=quiet) selection=1 ;;
        --preset=workload) selection=2 ;;
        --preset=max) selection=4 ;;
        --pwm=*)
            fixed_pwm_arg=${1#*=}
            [[ $fixed_pwm_arg =~ ^[0-9]{1,3}$ ]] && (( fixed_pwm_arg <= 255 )) || {
                printf 'PWM must be an integer from 0 to 255.\n' >&2; exit 2;
            }
            selection=5
            ;;
        --target-c=*)
            target_c=${1#*=}
            [[ $target_c =~ ^[0-9]{2}$ ]] && (( target_c >= 50 && target_c <= 75 )) || {
                printf 'Target must be an integer from 50 to 75 C.\n' >&2; exit 2;
            }
            selection=3
            ;;
        *) usage >&2; exit 2 ;;
    esac
fi

if [[ -z $selection ]]; then
    printf '%s\n' 'RX 570 fan control' \
        "Device: ${rx570_devices[0]##*/}" \
        "Temperature: $(( $(read_value "$hwmon_dir/temp1_input") / 1000 )) C" \
        '1) Quiet · fixed 35% PWM' \
        '2) AI workload · fixed 65% PWM' \
        "3) Hold temperature near ${TARGET_DEFAULT_C} C · closed-loop PWM" \
        '4) Max cooling · fixed 100% PWM' \
        '5) Custom fixed PWM (0–255)' \
        '6) Reset to automatic control' \
        '7) Exit'
    read -r -p 'Select an option [1–7]: ' selection
fi

case $selection in
    1) fixed_pwm=90 ;;
    2) fixed_pwm=165 ;;
    3) fixed_pwm= ;;
    4) fixed_pwm=255 ;;
    5)
        if [[ -n $fixed_pwm_arg ]]; then
            fixed_pwm=$fixed_pwm_arg
        else
            read -r -p 'Enter fixed PWM value (0–255): ' fixed_pwm
        fi
        [[ $fixed_pwm =~ ^[0-9]{1,3}$ ]] && (( fixed_pwm <= 255 )) || {
            printf 'PWM must be an integer from 0 to 255.\n' >&2; exit 2;
        }
        ;;
    6)
        fan_sudo_validate
        printf '2\n' | fan_sudo tee "$hwmon_dir/pwm1_enable" >/dev/null
        printf 'RX 570 fan returned to automatic control.\n'
        exit 0
        ;;
    7) exit 0 ;;
    *) printf 'Invalid option.\n' >&2; exit 2 ;;
esac

fan_sudo_validate
write_sysfs() {
    local value=$1 file=$2
    printf '%s\n' "$value" | fan_sudo tee "$file" >/dev/null
}

if [[ $selection != 3 ]]; then
    write_sysfs 1 "$hwmon_dir/pwm1_enable"
    write_sysfs "$fixed_pwm" "$hwmon_dir/pwm1"
    printf 'RX 570 fan set to fixed PWM %d/255 (%d%%). It will stay manual until option 6 or reboot.\n' \
        "$fixed_pwm" "$((fixed_pwm * 100 / 255))"
    exit 0
fi

pwm_max=$(read_value "$hwmon_dir/pwm1_max" 2>/dev/null || printf 255)
[[ $pwm_max =~ ^[1-9][0-9]*$ ]] || pwm_max=255
current_pwm=$(read_value "$hwmon_dir/pwm1" 2>/dev/null || printf 165)
[[ $current_pwm =~ ^[0-9]+$ ]] || current_pwm=165
(( current_pwm <= pwm_max )) || current_pwm=$pwm_max
min_pwm=$((MIN_CONTROL_PWM * pwm_max / 255))

restore_automatic() {
    local status=$?
    trap - EXIT INT TERM HUP
    if [[ ${target_mode_active:-0} == 1 ]]; then
        if printf '2\n' | fan_sudo tee "$hwmon_dir/pwm1_enable" >/dev/null; then
            printf '\nRX 570 fan returned to automatic control.\n' >&2
        else
            printf '\nCould not restore automatic fan control; use option 6 after checking the card.\n' >&2
        fi
    fi
    return "$status"
}
target_mode_active=1
trap restore_automatic EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
write_sysfs 1 "$hwmon_dir/pwm1_enable"
write_sysfs "$current_pwm" "$hwmon_dir/pwm1"
printf 'RX 570 temperature control · target %d C · band %d–%d C · sample %ds · Ctrl+C restores automatic mode\n' \
    "$target_c" "$((target_c - 2))" "$((target_c + 2))" "$SAMPLE_SECONDS"

last_refresh=$(date +%s)
while true; do
    temp_raw=$(read_value "$hwmon_dir/temp1_input" 2>/dev/null || true)
    if [[ ! $temp_raw =~ ^[0-9]+$ ]]; then
        printf 'Temperature sensor read failed; stopping target mode and restoring automatic control.\n' >&2
        exit 1
    fi
    temp_millic=$temp_raw
    old_pwm=$current_pwm
    if (( temp_millic >= (target_c + 12) * 1000 )); then
        current_pwm=$pwm_max
    elif (( temp_millic >= (target_c + 2) * 1000 )); then
        current_pwm=$((current_pwm + PWM_STEP_UP * pwm_max / 255))
        (( current_pwm <= pwm_max )) || current_pwm=$pwm_max
    elif (( temp_millic <= (target_c - 3) * 1000 )); then
        current_pwm=$((current_pwm - PWM_STEP_DOWN * pwm_max / 255))
        (( current_pwm >= min_pwm )) || current_pwm=$min_pwm
    fi
    if (( current_pwm != old_pwm )); then
        write_sysfs "$current_pwm" "$hwmon_dir/pwm1"
    fi
    now=$(date +%s)
    if (( now - last_refresh >= 60 )); then
        fan_sudo_validate
        last_refresh=$now
    fi
    fan_rpm=$(read_value "$hwmon_dir/fan1_input" 2>/dev/null || printf '?')
    printf '%s · temp %.1f/%d C · PWM %d/%d (%d%%) · fan %s RPM\n' \
        "$(date +%H:%M:%S)" "$(awk -v t="$temp_millic" 'BEGIN { printf "%.1f", t/1000 }')" \
        "$target_c" "$current_pwm" "$pwm_max" "$((current_pwm * 100 / pwm_max))" "$fan_rpm"
    sleep "$SAMPLE_SECONDS"
done
