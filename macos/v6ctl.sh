#!/bin/bash
set -eEuo pipefail
# shellcheck source=macos/v6-common.sh
source "$(dirname "${BASH_SOURCE[0]}")/v6-common.sh"

lock() {
    local owner
    mkdir -p "$RUN_DIR" "$STATE_DIR"
    chmod 700 "$STATE_DIR"
    if ! mkdir "$RUN_DIR/v6only.lock" 2>/dev/null; then
        owner=$(cat "$RUN_DIR/v6only.lock/pid" 2>/dev/null || true)
        if [[ "$owner" =~ ^[0-9]+$ ]] && ! kill -0 "$owner" 2>/dev/null; then
            rm -f "$RUN_DIR/v6only.lock/pid"
            rmdir "$RUN_DIR/v6only.lock"
            mkdir "$RUN_DIR/v6only.lock"
        else
            die '另一个配置操作正在执行。'; return 1
        fi
    fi
    printf '%s\n' "$$" > "$RUN_DIR/v6only.lock/pid"
    trap 'rm -f "$RUN_DIR/v6only.lock/pid"; rmdir "$RUN_DIR/v6only.lock"' EXIT
}

save_originals() {
    local stage
    if [[ -d "$ORIGINAL" ]]; then
        [[ "$(cat "$ORIGINAL/service")" == "$SERVICE" ]] || die '请先关闭原网络服务上的配置。'
        return
    fi
    stage=$(mktemp -d "$STATE_DIR/snapshot.XXXXXX")
    printf '%s\n' "$SERVICE" > "$stage/service"
    current_dns > "$stage/dns" || { rm -rf "$stage"; return 1; }
    # Never preserve a dead process-local resolver as the original configuration.
    if grep -Eq '^(127\.|::1$|0\.0\.0\.0$|::$)' "$stage/dns"; then
        rm -rf "$stage"
        die '原始 DNS 指向本机，请先恢复该网络服务的真实 DNS 后重试。'; return 1
    fi
    printf '%s\n' "$IFACE" > "$stage/interface"
    current_bypass > "$stage/bypass"
    for kind in webproxy securewebproxy socksfirewallproxy; do
        networksetup -get"$kind" "$SERVICE" | awk '/^Enabled:/{print $2;exit}' > "$stage/proxy.$kind"
    done
    networksetup -getautoproxyurl "$SERVICE" > "$stage/proxy.pac"
    if [[ -e "$RESOLVER_DIR/$PORTAL_HOST" ]]; then
        [[ ! -L "$RESOLVER_DIR/$PORTAL_HOST" ]] || die '网关 resolver 是符号链接，请先检查。'
        cp -p "$RESOLVER_DIR/$PORTAL_HOST" "$stage/resolver"
    fi
    mv "$stage" "$ORIGINAL"
}

set_dns_file() {
    local item values=()
    while IFS= read -r item; do [[ -z "$item" ]] || values+=("$item"); done < "$1"
    [[ ${#values[@]} -gt 0 ]] || values=(Empty)
    networksetup -setdnsservers "$SERVICE" "${values[@]}"
}
set_bypass_file() {
    local item values=()
    while IFS= read -r item; do [[ -z "$item" ]] || values+=("$item"); done < "$1"
    [[ ${#values[@]} -gt 0 ]] || values=(Empty)
    networksetup -setproxybypassdomains "$SERVICE" "${values[@]}"
}

# Restore only values still owned by this tool; preserve later user edits.
restore() {
    local failed=0 token dns saved_service
    if [[ -d "$ORIGINAL" ]]; then
        if saved_service=$(cat "$ORIGINAL/service") && [[ -n "$saved_service" ]]; then SERVICE="$saved_service";
        else failed=1; fi
        # An invalid snapshot remains pending even if DNS was changed again.
        if [[ ! -f "$ORIGINAL/dns" ]] || grep -Eq '^(127\.|::1$|0\.0\.0\.0$|::$)' "$ORIGINAL/dns"; then failed=1; fi
        if dns=$(current_dns); then
            if [[ "$dns" == "$(desired_dns)" || "$dns" == $'202.112.128.50\n202.112.128.51\n2400:3200::1' ]]; then
                if grep -Eq '^(127\.|::1$|0\.0\.0\.0$|::$)' "$ORIGINAL/dns"; then
                    # Keep the poisoned snapshot for manual recovery; still stop
                    # the core and remove independently owned rules below.
                    printf '原始 DNS 快照指向本机，需手动恢复真实 DNS。\n' >&2
                    failed=1
                else set_dns_file "$ORIGINAL/dns" || failed=1; fi
            fi
        else
            failed=1
        fi
        if [[ -f "$STATE_DIR/bypass.added" ]]; then
            # We add a separate exact-host entry; preserve all other entries,
            # including domains the user added after activation.
            if current_bypass > "$STATE_DIR/bypass.current"; then
                awk -v host="$PORTAL_HOST" '$0 != host' "$STATE_DIR/bypass.current" > "$STATE_DIR/bypass.restore"
                set_bypass_file "$STATE_DIR/bypass.restore" || failed=1
            else
                failed=1
            fi
        fi
        if [[ -f "$RESOLVER_DIR/$PORTAL_HOST" ]] &&
            [[ "$(cat "$RESOLVER_DIR/$PORTAL_HOST")" == "$(desired_resolver)" ]]; then
            if [[ -f "$ORIGINAL/resolver" ]]; then
                cp -p "$ORIGINAL/resolver" "$RESOLVER_DIR/$PORTAL_HOST" || failed=1
            else
                rm -f "$RESOLVER_DIR/$PORTAL_HOST" || failed=1
            fi
        fi
    fi
    if [[ -f "$STATE_DIR/proxy.managed" && -d "$ORIGINAL" ]]; then
        for kind in webproxy securewebproxy socksfirewallproxy; do
            current=$(networksetup -get"$kind" "$SERVICE" | awk '/^Enabled:/{print $2;exit}') || { failed=1; continue; }
            if [[ "$current" == No && -f "$ORIGINAL/proxy.$kind" ]]; then
                original=$(cat "$ORIGINAL/proxy.$kind")
                if [[ "$original" == Yes ]]; then networksetup -set"$kind"state "$SERVICE" on || failed=1; fi
            fi
        done
    fi
    if [[ -f "$STATE_DIR/proxy.managed" && -f "$ORIGINAL/proxy.pac" ]]; then
        pac=$(networksetup -getautoproxyurl "$SERVICE") || { failed=1; pac=''; }
        if printf '%s\n' "$pac" | grep -Fxq "URL: $PAC_URL"; then
            networksetup -setautoproxystate "$SERVICE" off || failed=1
            old_url=$(sed -n 's/^URL: //p' "$ORIGINAL/proxy.pac")
            networksetup -setautoproxyurl "$SERVICE" "$old_url" || failed=1
            if grep -q '^Enabled: Yes' "$ORIGINAL/proxy.pac"; then networksetup -setautoproxystate "$SERVICE" on || failed=1; else networksetup -setautoproxystate "$SERVICE" off || failed=1; fi
        fi
    fi
    if [[ -f "$STATE_DIR/pf.loaded" ]]; then
        pfctl -a "$PF_ANCHOR" -F rules || failed=1
    fi
    if [[ -f "$STATE_DIR/pf.token" ]]; then
        token=$(cat "$STATE_DIR/pf.token")
        if pfctl -s References 2>/dev/null | grep -Fwq "$token"; then
            pfctl -X "$token" || failed=1
        fi
    fi
    stop_core || failed=1
    if [[ "$failed" -eq 0 ]]; then
        rm -rf "$ORIGINAL"
        rm -f "$MARKER" "$STATE_DIR/pf.loaded" "$STATE_DIR/pf.token" \
            "$STATE_DIR/pf.expected" "$STATE_DIR/bypass.expected" "$STATE_DIR/bypass.added" \
            "$STATE_DIR/bypass.current" "$STATE_DIR/bypass.restore" "$STATE_DIR/rules.signature" "$STATE_DIR/proxy.managed"
    fi
    return "$failed"
}

apply_failed() {
    local status=$?
    trap - ERR
    set +e
    printf '配置失败，正在撤销本次管理的网络设置。\n' >&2
    if restore; then
        # Restore connectivity immediately, then retry with a finite cooldown.
        # Manual off still writes an empty, indefinite pause.
        printf '%s\n' "$(( $(date +%s) + RETRY_INTERVAL ))" > "$SUSPEND"
    else
        printf '部分回滚失败，快照保留于 %s。\n' "$STATE_DIR" >&2
    fi
    exit "$status"
}

on() {
    local addresses result token resolver_tmp
    if ! campus; then
        if [[ -d "$ORIGINAL" ]]; then off auto; fi
        die '当前未识别到校园网，未开启配置。'; return 1
    fi
    if configuration_active; then
        rm -f "$SUSPEND"
        printf '配置已生效，无需重复应用。\n'
        return
    fi
    [[ "$IFACE" =~ ^[a-zA-Z][a-zA-Z0-9]*$ ]] || die '非法网卡名称。'
    addresses=$(ifconfig "$IFACE" inet6)
    local mode
    mode=$(campus_mode)
    if [[ "$mode" == dns ]]; then
        save_originals
        trap apply_failed ERR
        start_core
        networksetup -setdnsservers "$SERVICE" "${DNS_SERVERS[@]}"
        rules_signature > "$STATE_DIR/rules.signature"
        touch "$MARKER"
        configuration_active || die '轻量模式未生效。'
        validate_forwarding || die 'DNS 连通性检测失败，恢复原网络。'
        rm -f "$SUSPEND"
        trap - ERR
        printf '轻量模式已开启。\n'
        return
    fi
    if [[ "$mode" == strict || ( "$mode" != fallback && ! -f "$STATE_DIR/allow-ipv4-fallback.flag" ) ]]; then
        printf '%s\n' "$addresses" | grep -Eq 'inet6 [23][0-9a-fA-F]{3}:' || die '该接口暂无全球 IPv6 地址。'
    fi
    pf_hook_present || die 'PF 主规则缺少 com.apple/* 入口；请按 README 迁移旧版，未修改网络。'
    pfctl -n -a "$PF_ANCHOR" -D "v6only_if=$IFACE" -f "$V6_DIR/anchor-v6only"
    [[ ! -L "$RESOLVER_DIR/$PORTAL_HOST" ]] || die '网关 resolver 是符号链接，请先检查。'
    save_originals
    trap apply_failed ERR
    current_bypass > "$STATE_DIR/bypass.expected"
    if ! tr ',;' '\n\n' < "$STATE_DIR/bypass.expected" | grep -Fxq "$PORTAL_HOST"; then
        touch "$STATE_DIR/bypass.added"
        printf '%s\n' "$PORTAL_HOST" >> "$STATE_DIR/bypass.expected"
    fi
    start_core
    if ! local_proxy_active; then
        for kind in webproxy securewebproxy socksfirewallproxy; do networksetup -set"$kind"state "$SERVICE" off; done
        touch "$STATE_DIR/proxy.managed"
        networksetup -setautoproxyurl "$SERVICE" "$PAC_URL"
        networksetup -setautoproxystate "$SERVICE" on
    fi
    networksetup -setdnsservers "$SERVICE" "${DNS_SERVERS[@]}"
    set_bypass_file "$STATE_DIR/bypass.expected"
    if [[ ! -d "$RESOLVER_DIR" ]]; then mkdir -m 755 "$RESOLVER_DIR"; fi
    resolver_tmp=$(mktemp "$RESOLVER_DIR/.v6only.XXXXXX")
    desired_resolver > "$resolver_tmp"
    chmod 644 "$resolver_tmp"
    mv "$resolver_tmp" "$RESOLVER_DIR/$PORTAL_HOST"
    pfctl -a "$PF_ANCHOR" -D "v6only_if=$IFACE" -f "$V6_DIR/anchor-v6only"
    touch "$STATE_DIR/pf.loaded"
    token=$(cat "$STATE_DIR/pf.token" 2>/dev/null || true)
    if ! pfctl -s info 2>/dev/null | grep -q '^Status: Enabled'; then
        result=$(pfctl -E 2>&1)
        token=$(printf '%s\n' "$result" | awk '/Token[[:space:]]*:/ {print $NF; exit}')
        [[ "$token" =~ ^[0-9]+$ ]] || die "无法读取 PF 引用令牌：$result"
        printf '%s\n' "$token" > "$STATE_DIR/pf.token"
    fi
    pfctl -a "$PF_ANCHOR" -sr > "$STATE_DIR/pf.expected"
    rules_signature > "$STATE_DIR/rules.signature"
    touch "$MARKER"
    configuration_active || die '配置读回校验失败。'
    validate_forwarding || die '转发后的 DNS/TLS 连通性验证失败，恢复原网络。'
    rm -f "$SUSPEND"
    trap - ERR
    if [[ -f "$STATE_DIR/allow-ipv4-fallback.flag" ]]; then printf '已启用 IPv6 优先转发，连接失败时允许 IPv4 回退。\n';
    else printf '已启用严格 IPv6 转发；仅无 AAAA 记录的目标使用 IPv4。\n'; fi
}

off() {
    local mode="${1:-manual}"
    if [[ -f "$MARKER" && ! -d "$ORIGINAL" ]]; then
        stop_core || true
        die '旧版缺少设置快照，已停止核心；请手动检查 DNS 和代理。'; return 1
    fi
    restore
    if [[ "$mode" == manual ]]; then
        : > "$SUSPEND"
    fi
    printf '已撤销 v6only 管理的设置，保留其他代理和 PF 规则。\n'
}

main() {
    require_root
    umask 077
    case "${1:-status}" in
        on) lock; on;;
        off) lock; off "${2:-manual}";;
        policy-changed|fallback-on|fallback-off)
            lock
            local was_active=0
            if [[ "$1" == fallback-on ]]; then
                printf 'enabled\n' > "$STATE_DIR/allow-ipv4-fallback.flag.tmp"
                mv "$STATE_DIR/allow-ipv4-fallback.flag.tmp" "$STATE_DIR/allow-ipv4-fallback.flag"
            elif [[ "$1" == fallback-off ]]; then rm -f "$STATE_DIR/allow-ipv4-fallback.flag"; fi
            [[ ! -f "$MARKER" ]] || was_active=1
            restore || return 1
            if [[ "$was_active" == 1 ]] && ! suspended; then on; fi;;
        status)
            if configuration_active; then printf '转发配置已生效。\n';
            else die '配置未完整生效。'; fi;;
        *) die '用法：v6ctl.sh on | off [auto] | status';;
    esac
}
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then main "$@"; fi
