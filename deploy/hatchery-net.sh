#!/usr/bin/env bash
set -euo pipefail

TAP_DEV="${HATCHERY_TAP_DEV:-hatchery-tap0}"
VMM_USER="${HATCHERY_VMM_USER:-hatchery-vmm}"
HOST_CIDR="${HATCHERY_HOST_CIDR:-10.200.0.1/30}"
HOST_IP="${HOST_CIDR%%/*}"
GUEST_IP="${HATCHERY_GUEST_IP:-10.200.0.2}"
SUBNET_CIDR="${HATCHERY_SUBNET_CIDR:-10.200.0.0/30}"
FORGEJO_PORT="${HATCHERY_FORGEJO_PORT:-8098}"

INPUT_CHAIN="HATCHERY-INPUT"
FORWARD_CHAIN="HATCHERY-FORWARD"
PREROUTING_CHAIN="HATCHERY-PREROUTING"
POSTROUTING_CHAIN="HATCHERY-POSTROUTING"

detect_uplink() {
    if [[ -n "${HATCHERY_UPLINK_IFACE:-}" ]]; then
        printf '%s\n' "$HATCHERY_UPLINK_IFACE"
        return
    fi
    ip -4 route show default | awk '/default/ {for (i = 1; i <= NF; i++) if ($i == "dev") {print $(i + 1); exit}}'
}

ensure_chain() {
    local bin="$1" table="$2" chain="$3"
    if ! "$bin" -w -t "$table" -n -L "$chain" >/dev/null 2>&1; then
        "$bin" -w -t "$table" -N "$chain"
    fi
    "$bin" -w -t "$table" -F "$chain"
}

ensure_jump() {
    local bin="$1" table="$2" parent="$3" pos="$4"
    shift 4
    if ! "$bin" -w -t "$table" -C "$parent" "$@" >/dev/null 2>&1; then
        if [[ "$pos" == "I" ]]; then
            "$bin" -w -t "$table" -I "$parent" 1 "$@"
        else
            "$bin" -w -t "$table" -A "$parent" "$@"
        fi
    fi
}

delete_jump() {
    local bin="$1" table="$2" parent="$3"
    shift 3
    while "$bin" -w -t "$table" -C "$parent" "$@" >/dev/null 2>&1; do
        "$bin" -w -t "$table" -D "$parent" "$@"
    done
}

delete_chain() {
    local bin="$1" table="$2" chain="$3"
    if "$bin" -w -t "$table" -n -L "$chain" >/dev/null 2>&1; then
        "$bin" -w -t "$table" -F "$chain"
        "$bin" -w -t "$table" -X "$chain"
    fi
}

up() {
    local uplink
    uplink=$(detect_uplink)
    if [[ -z "$uplink" ]]; then
        echo "hatchery-net: could not detect default IPv4 uplink interface" >&2
        exit 1
    fi

    if ! ip link show "$TAP_DEV" >/dev/null 2>&1; then
        ip tuntap add dev "$TAP_DEV" mode tap user "$VMM_USER"
    fi
    ip addr replace "$HOST_CIDR" dev "$TAP_DEV"
    ip link set dev "$TAP_DEV" up

    sysctl -q -w net.ipv4.ip_forward=1
    sysctl -q -w "net.ipv4.conf.${TAP_DEV}.route_localnet=1"

    # Scoped DNAT: allow ONLY the configured local Forgejo HTTP port via the TAP gateway.
    ensure_chain iptables nat "$PREROUTING_CHAIN"
    if [[ -n "$FORGEJO_PORT" && "$FORGEJO_PORT" != "0" ]]; then
        iptables -w -t nat -A "$PREROUTING_CHAIN" -i "$TAP_DEV" -s "${GUEST_IP}/32" -d "$HOST_IP" -p tcp --dport "$FORGEJO_PORT" -j DNAT --to-destination "127.0.0.1:${FORGEJO_PORT}"
    fi
    ensure_jump iptables nat PREROUTING I -i "$TAP_DEV" -j "$PREROUTING_CHAIN"

    # Host isolation: allow only DNS and the scoped local Forgejo port on INPUT.
    ensure_chain iptables filter "$INPUT_CHAIN"
    iptables -w -A "$INPUT_CHAIN" -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
    iptables -w -A "$INPUT_CHAIN" -p udp -d "$HOST_IP" --dport 53 -j ACCEPT
    iptables -w -A "$INPUT_CHAIN" -p tcp -d "$HOST_IP" --dport 53 -j ACCEPT
    if [[ -n "$FORGEJO_PORT" && "$FORGEJO_PORT" != "0" ]]; then
        iptables -w -A "$INPUT_CHAIN" -p tcp -s "${GUEST_IP}/32" -d 127.0.0.1 --dport "$FORGEJO_PORT" -j ACCEPT
    fi
    iptables -w -A "$INPUT_CHAIN" -j DROP
    ensure_jump iptables filter INPUT I -i "$TAP_DEV" -j "$INPUT_CHAIN"

    # Controlled outbound internet: block private, LAN, Docker, Tailscale, and link-local ranges.
    ensure_chain iptables filter "$FORWARD_CHAIN"
    iptables -w -A "$FORWARD_CHAIN" -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
    for blocked in 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.168.0.0/16 224.0.0.0/4 240.0.0.0/4; do
        iptables -w -A "$FORWARD_CHAIN" -i "$TAP_DEV" -d "$blocked" -j DROP
    done
    iptables -w -A "$FORWARD_CHAIN" -i "$TAP_DEV" -o "$uplink" -s "${GUEST_IP}/32" -j ACCEPT
    iptables -w -A "$FORWARD_CHAIN" -j DROP
    ensure_jump iptables filter FORWARD I -o "$TAP_DEV" -j "$FORWARD_CHAIN"
    ensure_jump iptables filter FORWARD I -i "$TAP_DEV" -j "$FORWARD_CHAIN"

    # NAT / masquerade outbound guest traffic on the uplink.
    ensure_chain iptables nat "$POSTROUTING_CHAIN"
    iptables -w -t nat -A "$POSTROUTING_CHAIN" -s "$SUBNET_CIDR" -o "$uplink" -j MASQUERADE
    ensure_jump iptables nat POSTROUTING A -s "$SUBNET_CIDR" -j "$POSTROUTING_CHAIN"

    # Block IPv6 from the TAP interface so IPv4 isolation cannot be bypassed.
    ensure_chain ip6tables filter "$INPUT_CHAIN"
    ip6tables -w -A "$INPUT_CHAIN" -j DROP
    ensure_jump ip6tables filter INPUT I -i "$TAP_DEV" -j "$INPUT_CHAIN"

    ensure_chain ip6tables filter "$FORWARD_CHAIN"
    ip6tables -w -A "$FORWARD_CHAIN" -j DROP
    ensure_jump ip6tables filter FORWARD I -o "$TAP_DEV" -j "$FORWARD_CHAIN"
    ensure_jump ip6tables filter FORWARD I -i "$TAP_DEV" -j "$FORWARD_CHAIN"
}

down() {
    delete_jump iptables filter INPUT -i "$TAP_DEV" -j "$INPUT_CHAIN"
    delete_jump iptables filter FORWARD -i "$TAP_DEV" -j "$FORWARD_CHAIN"
    delete_jump iptables filter FORWARD -o "$TAP_DEV" -j "$FORWARD_CHAIN"
    delete_jump iptables nat PREROUTING -i "$TAP_DEV" -j "$PREROUTING_CHAIN"
    delete_jump iptables nat POSTROUTING -s "$SUBNET_CIDR" -j "$POSTROUTING_CHAIN"
    delete_chain iptables filter "$INPUT_CHAIN"
    delete_chain iptables filter "$FORWARD_CHAIN"
    delete_chain iptables nat "$PREROUTING_CHAIN"
    delete_chain iptables nat "$POSTROUTING_CHAIN"

    delete_jump ip6tables filter INPUT -i "$TAP_DEV" -j "$INPUT_CHAIN"
    delete_jump ip6tables filter FORWARD -i "$TAP_DEV" -j "$FORWARD_CHAIN"
    delete_jump ip6tables filter FORWARD -o "$TAP_DEV" -j "$FORWARD_CHAIN"
    delete_chain ip6tables filter "$INPUT_CHAIN"
    delete_chain ip6tables filter "$FORWARD_CHAIN"

    if ip link show "$TAP_DEV" >/dev/null 2>&1; then
        ip link delete dev "$TAP_DEV"
    fi
}

case "${1:-}" in
    up) up ;;
    down) down ;;
    *)
        echo "usage: $0 {up|down}" >&2
        exit 2
        ;;
esac
