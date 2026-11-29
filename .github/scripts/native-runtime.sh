#!/usr/bin/env bash
# Only run ldd on our freshly built client, never on downloaded executables.
set -euo pipefail
binary=$1
out=$2
mkdir -p "$out"
readelf -d "$binary" > "$out/needed.txt"
ldd "$binary" > "$out/ldd.txt"
sha256sum "$binary" > "$out/binary.sha256"
: > "$out/runtime.tsv"
while read -r name arrow path rest; do
    case "$name" in
        linux-vdso.so.*) continue ;;
        /*) path=$name ;;
        *) [[ "$arrow" == '=>' && "$path" == /* ]] || {
               printf 'Unresolved loader entry: %s %s %s %s\n' "$name" "$arrow" "$path" "$rest" >&2
               exit 2
           } ;;
    esac
    [[ -f "$path" ]] || exit 2
    owner=''
    # Debian merged-/usr paths may differ from the spelling in dpkg's file list.
    for candidate in "$path" "$(readlink -f "$path")" "/${path#/usr/}"; do
        if match=$(dpkg-query -S "$candidate" 2>/dev/null); then
            [[ "$match" != *$'\n'* && "$match" == *': /'* ]] || exit 2
            owner=${match%%: /*}
            [[ "$owner" != *,* ]] || exit 2
            break
        fi
    done
    [[ -n "$owner" ]] || { printf 'No Debian owner: %s\n' "$path" >&2; exit 2; }
    package=$(dpkg-query -W -f='${Package}\t${Version}\t${db:Status-Status}' "$owner")
    [[ "$package" == *$'\tinstalled' ]] || exit 2
    printf '%s\t%s\n' "${package%$'\tinstalled'}" "$path" >> "$out/runtime.tsv"
done < "$out/ldd.txt"
[[ -s "$out/runtime.tsv" ]] || exit 2
printf '%s\n' 'Boundary: DT_NEEDED closure only; Mesa/GLVND drivers, ALSA plugins, Pulse/JACK backends and other dlopen libraries are NOT inventoried.' > "$out/coverage.txt"
