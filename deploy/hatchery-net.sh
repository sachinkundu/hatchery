#!/usr/bin/env bash
set -euo pipefail

VMM_USER="${HATCHERY_VMM_USER:-hatchery-vmm}"
FORGEJO_PORT="${HATCHERY_FORGEJO_PORT:-8098}"
PRIMARY_HOST_IP="10.200.0.1"
DNS_LISTENER_IP="${HATCHERY_DNS_IP:-10.200.0.1}"

# Pre-provisioned 3-slot isolated /30 Firecracker TAP pool:
#   Slot 0: hatchery-tap0, host 10.200.0.1/30, guest 10.200.0.2/30, MAC 02:fc:00:00:00:01
#   Slot 1: hatchery-tap1, host 10.200.0.5/30, guest 10.200.0.6/30, MAC 02:fc:00:00:00:02
#   Slot 2: hatchery-tap2, host 10.200.0.9/30, guest 10.200.0.10/30, MAC 02:fc:00:00:00:03
TAP_DEVS=("hatchery-tap0" "hatchery-tap1" "hatchery-tap2")
HOST_CIDRS=("10.200.0.1/30" "10.200.0.5/30" "10.200.0.9/30")
HOST_IPS=("10.200.0.1" "10.200.0.5" "10.200.0.9")
GUEST_IPS=("10.200.0.2" "10.200.0.6" "10.200.0.10")
SUBNET_CIDRS=("10.200.0.0/30" "10.200.0.4/30" "10.200.0.8/30")

LEGACY_TAP_DEV="${HATCHERY_TAP_DEV:-}"
LEGACY_SUBNET_CIDR="${HATCHERY_SUBNET_CIDR:-}"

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

in_array() {
    local needle="$1"
    shift
    local item
    for item in "$@"; do
        if [[ "$item" == "$needle" ]]; then
            return 0
        fi
    done
    return 1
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

cleanup_legacy_custom() {
    if [[ -n "$LEGACY_TAP_DEV" ]] && ! in_array "$LEGACY_TAP_DEV" "${TAP_DEVS[@]}"; then
        delete_jump iptables filter INPUT -i "$LEGACY_TAP_DEV" -j "$INPUT_CHAIN"
        delete_jump iptables filter FORWARD -i "$LEGACY_TAP_DEV" -j "$FORWARD_CHAIN"
        delete_jump iptables filter FORWARD -o "$LEGACY_TAP_DEV" -j "$FORWARD_CHAIN"
        delete_jump iptables nat PREROUTING -i "$LEGACY_TAP_DEV" -j "$PREROUTING_CHAIN"
        delete_jump ip6tables filter INPUT -i "$LEGACY_TAP_DEV" -j "$INPUT_CHAIN"
        delete_jump ip6tables filter FORWARD -i "$LEGACY_TAP_DEV" -j "$FORWARD_CHAIN"
        delete_jump ip6tables filter FORWARD -o "$LEGACY_TAP_DEV" -j "$FORWARD_CHAIN"
        if ip link show "$LEGACY_TAP_DEV" >/dev/null 2>&1; then
            ip link delete dev "$LEGACY_TAP_DEV"
        fi
    fi
    if [[ -n "$LEGACY_SUBNET_CIDR" ]] && ! in_array "$LEGACY_SUBNET_CIDR" "${SUBNET_CIDRS[@]}"; then
        delete_jump iptables nat POSTROUTING -s "$LEGACY_SUBNET_CIDR" -j "$POSTROUTING_CHAIN"
    fi
}

up() {
    local uplink
    uplink=$(detect_uplink)
    if [[ -z "$uplink" ]]; then
        echo "hatchery-net: could not detect default IPv4 uplink interface" >&2
        exit 1
    fi

    cleanup_legacy_custom

    sysctl -q -w net.ipv4.ip_forward=1
    local i tap host_cidr host_ip guest_ip subnet src_tap dst_tap blocked
    for i in "${!TAP_DEVS[@]}"; do
        tap="${TAP_DEVS[$i]}"
        host_cidr="${HOST_CIDRS[$i]}"
        if ! ip link show "$tap" >/dev/null 2>&1; then
            ip tuntap add dev "$tap" mode tap user "$VMM_USER"
        fi
        ip addr replace "$host_cidr" dev "$tap"
        ip link set dev "$tap" up
        sysctl -q -w "net.ipv4.conf.${tap}.route_localnet=1"
    done

    # Scoped DNAT: forward per-slot DNS :53 to DNS_LISTENER_IP:53 and allow ONLY
    # the configured local Forgejo HTTP port (both via the slot gateway and 10.200.0.1).
    ensure_chain iptables nat "$PREROUTING_CHAIN"
    for i in "${!TAP_DEVS[@]}"; do
        tap="${TAP_DEVS[$i]}"
        host_ip="${HOST_IPS[$i]}"
        guest_ip="${GUEST_IPS[$i]}"

        if [[ "$host_ip" != "$DNS_LISTENER_IP" ]]; then
            iptables -w -t nat -A "$PREROUTING_CHAIN" -i "$tap" -s "${guest_ip}/32" -d "$host_ip" -p udp --dport 53 -j DNAT --to-destination "${DNS_LISTENER_IP}:53"
            iptables -w -t nat -A "$PREROUTING_CHAIN" -i "$tap" -s "${guest_ip}/32" -d "$host_ip" -p tcp --dport 53 -j DNAT --to-destination "${DNS_LISTENER_IP}:53"
        fi

        if [[ -n "$FORGEJO_PORT" && "$FORGEJO_PORT" != "0" ]]; then
            iptables -w -t nat -A "$PREROUTING_CHAIN" -i "$tap" -s "${guest_ip}/32" -d "$host_ip" -p tcp --dport "$FORGEJO_PORT" -j DNAT --to-destination "127.0.0.1:${FORGEJO_PORT}"
            if [[ "$host_ip" != "$PRIMARY_HOST_IP" ]]; then
                iptables -w -t nat -A "$PREROUTING_CHAIN" -i "$tap" -s "${guest_ip}/32" -d "$PRIMARY_HOST_IP" -p tcp --dport "$FORGEJO_PORT" -j DNAT --to-destination "127.0.0.1:${FORGEJO_PORT}"
            fi
        fi

        ensure_jump iptables nat PREROUTING I -i "$tap" -j "$PREROUTING_CHAIN"
    done

    # Host isolation: allow only DNS :53 and the scoped local Forgejo port on INPUT.
    ensure_chain iptables filter "$INPUT_CHAIN"
    iptables -w -A "$INPUT_CHAIN" -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
    for i in "${!TAP_DEVS[@]}"; do
        tap="${TAP_DEVS[$i]}"
        guest_ip="${GUEST_IPS[$i]}"
        iptables -w -A "$INPUT_CHAIN" -i "$tap" -s "${guest_ip}/32" -p udp -d "$DNS_LISTENER_IP" --dport 53 -j ACCEPT
        iptables -w -A "$INPUT_CHAIN" -i "$tap" -s "${guest_ip}/32" -p tcp -d "$DNS_LISTENER_IP" --dport 53 -j ACCEPT
        if [[ -n "$FORGEJO_PORT" && "$FORGEJO_PORT" != "0" ]]; then
            iptables -w -A "$INPUT_CHAIN" -i "$tap" -p tcp -s "${guest_ip}/32" -d 127.0.0.1 --dport "$FORGEJO_PORT" -j ACCEPT
        fi
    done
    iptables -w -A "$INPUT_CHAIN" -j DROP
    for tap in "${TAP_DEVS[@]}"; do
        ensure_jump iptables filter INPUT I -i "$tap" -j "$INPUT_CHAIN"
    done

    # VM-to-VM isolation + controlled outbound internet:
    # 1. Strictly DROP all traffic between any two hatchery-tap* interfaces.
    # 2. Block private, LAN, Docker, Tailscale, link-local, multicast, and reserved ranges.
    # 3. Allow outbound internet ONLY from each slot's exact guest /32 IP via uplink.
    ensure_chain iptables filter "$FORWARD_CHAIN"
    for src_tap in "${TAP_DEVS[@]}"; do
        for dst_tap in "${TAP_DEVS[@]}"; do
            iptables -w -A "$FORWARD_CHAIN" -i "$src_tap" -o "$dst_tap" -j DROP
        done
    done
    iptables -w -A "$FORWARD_CHAIN" -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
    for tap in "${TAP_DEVS[@]}"; do
        for blocked in 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.168.0.0/16 224.0.0.0/4 240.0.0.0/4; do
            iptables -w -A "$FORWARD_CHAIN" -i "$tap" -d "$blocked" -j DROP
        done
    done
    for i in "${!TAP_DEVS[@]}"; do
        iptables -w -A "$FORWARD_CHAIN" -i "${TAP_DEVS[$i]}" -o "$uplink" -s "${GUEST_IPS[$i]}/32" -j ACCEPT
    done
    iptables -w -A "$FORWARD_CHAIN" -j DROP
    for tap in "${TAP_DEVS[@]}"; do
        ensure_jump iptables filter FORWARD I -o "$tap" -j "$FORWARD_CHAIN"
        ensure_jump iptables filter FORWARD I -i "$tap" -j "$FORWARD_CHAIN"
    done

    # NAT / masquerade outbound guest traffic on the uplink for all 3 /30 subnets.
    ensure_chain iptables nat "$POSTROUTING_CHAIN"
    for subnet in "${SUBNET_CIDRS[@]}"; do
        iptables -w -t nat -A "$POSTROUTING_CHAIN" -s "$subnet" -o "$uplink" -j MASQUERADE
        ensure_jump iptables nat POSTROUTING A -s "$subnet" -j "$POSTROUTING_CHAIN"
    done

    # Block IPv6 across all TAP interfaces so IPv4 isolation cannot be bypassed.
    ensure_chain ip6tables filter "$INPUT_CHAIN"
    ip6tables -w -A "$INPUT_CHAIN" -j DROP
    ensure_chain ip6tables filter "$FORWARD_CHAIN"
    ip6tables -w -A "$FORWARD_CHAIN" -j DROP
    for tap in "${TAP_DEVS[@]}"; do
        ensure_jump ip6tables filter INPUT I -i "$tap" -j "$INPUT_CHAIN"
        ensure_jump ip6tables filter FORWARD I -o "$tap" -j "$FORWARD_CHAIN"
        ensure_jump ip6tables filter FORWARD I -i "$tap" -j "$FORWARD_CHAIN"
    done
}

down() {
    cleanup_legacy_custom

    local tap subnet
    for tap in "${TAP_DEVS[@]}"; do
        delete_jump iptables filter INPUT -i "$tap" -j "$INPUT_CHAIN"
        delete_jump iptables filter FORWARD -i "$tap" -j "$FORWARD_CHAIN"
        delete_jump iptables filter FORWARD -o "$tap" -j "$FORWARD_CHAIN"
        delete_jump iptables nat PREROUTING -i "$tap" -j "$PREROUTING_CHAIN"

        delete_jump ip6tables filter INPUT -i "$tap" -j "$INPUT_CHAIN"
        delete_jump ip6tables filter FORWARD -i "$tap" -j "$FORWARD_CHAIN"
        delete_jump ip6tables filter FORWARD -o "$tap" -j "$FORWARD_CHAIN"
    done
    for subnet in "${SUBNET_CIDRS[@]}"; do
        delete_jump iptables nat POSTROUTING -s "$subnet" -j "$POSTROUTING_CHAIN"
    done

    delete_chain iptables filter "$INPUT_CHAIN"
    delete_chain iptables filter "$FORWARD_CHAIN"
    delete_chain iptables nat "$PREROUTING_CHAIN"
    delete_chain iptables nat "$POSTROUTING_CHAIN"

    delete_chain ip6tables filter "$INPUT_CHAIN"
    delete_chain ip6tables filter "$FORWARD_CHAIN"

    for tap in "${TAP_DEVS[@]}"; do
        if ip link show "$tap" >/dev/null 2>&1; then
            ip link delete dev "$tap"
        fi
    done
}

case "${1:-}" in
    up) up ;;
    down) down ;;
    *)
        echo "usage: $0 {up|down}" >&2
        exit 2
        ;;
esac
