#!/bin/sh
# End-to-end test of bunshin. It needs KVM, a guest kernel and Xvfb on this computer,
# and downloads nothing: the test image is made of programs already installed.
# Usage: tests/integration.sh [build directory]
set -u
B=$(cd "${1:-build}" && pwd)
HERE=$(cd "$(dirname "$0")" && pwd)
export BUNSHIN_HOME=$(mktemp -d /tmp/cvm-test.XXXXXX)   # short: socket paths have a length limit
export BUNSHIN_PRIVATE=1 BUNSHIN_DENY=blocked.test BUNSHIN_IDLE_PAUSE=0 BUNSHIN_PORTS=80,443,18765 BUNSHIN_SAVE_KEY="correct horse"
cv="$B/bunshin"
fails=0
ok()   { echo "  ok    $1"; }
bad()  { echo "  FAIL  $1"; fails=$((fails + 1)); }
check() { # check DESCRIPTION EXPECTED ACTUAL
	case "$3" in *"$2"*) ok "$1" ;; *) bad "$1 (wanted '$2', got '$3')" ;; esac
}
cleanup() {
	for n in a b c d; do "$cv" rm $n >/dev/null 2>&1; done
	"$cv" template stop >/dev/null 2>&1
	"$cv" daemon stop >/dev/null 2>&1
	[ -n "${web:-}" ] && kill "$web" 2>/dev/null
	rm -rf "$BUNSHIN_HOME"
}
trap cleanup EXIT

echo "building the test image"
gcc -O2 -static -o "$B/xclient" "$HERE/xclient.c" || exit 1
"$HERE/mk-test-rootfs.sh" "$B/test-rootfs.tar" "$B/xclient" >/dev/null || exit 1
"$cv" image build --tar "$B/test-rootfs.tar" --setup - --size 256 --mem 512 -o "$BUNSHIN_HOME/test.ext4" >/dev/null || { bad "image build"; exit 1; }
ok "image built inside a machine, without root"

echo "template and copies"
"$cv" init --image "$BUNSHIN_HOME/test.ext4" --mem 512 >/dev/null || { bad "template start"; exit 1; }
ok "template ready"
out=$("$cv" create a b c 2>&1)
check "three desktops created" "desktop c is running" "$out"
echo "        $(echo "$out" | sed -n 's/.*(\(created in [0-9]* ms\)).*/\1/p' | tr '\n' ' ')"
check "each copy has its own host name" "b" "$("$cv" exec b hostname)"
ida=$("$cv" exec a cat /etc/machine-id); idb=$("$cv" exec b cat /etc/machine-id)
[ -n "$ida" ] && [ "$ida" != "$idb" ] && ok "each copy has its own machine id" || bad "machine ids: '$ida' '$idb'"
ra=$("$cv" exec a 'head -c 16 /dev/urandom | od -An -tx1'); rb=$("$cv" exec b 'head -c 16 /dev/urandom | od -An -tx1')
[ "$ra" != "$rb" ] && ok "copies draw different random numbers" || bad "same random numbers in two copies"
"$cv" exec a 'echo only-in-a > /root/mark' >/dev/null
check "a file written in one copy stays there" "No such file" "$("$cv" exec b 'cat /root/mark' 2>&1)"

echo "confinement"
pid=$("$B/bunshin-vmm" ctl a STATUS | tr ' ' '\n' | sed -n 's/^pid=//p')
stray=$(for f in /proc/$pid/fd/*; do readlink "$f"; done | grep -v -E "^($BUNSHIN_HOME/|/dev/kvm|/dev/null|socket:|pipe:|anon_inode:)" | tr '\n' ' ')
[ -z "$stray" ] && ok "the engine holds nothing open outside its machines and its disk image" || bad "the engine holds open: $stray"
check "the engine runs under a system call filter" "Seccomp:	2" "$(grep Seccomp: /proc/$pid/status)"
check "and can gain no privileges" "NoNewPrivs:	1" "$(grep NoNewPrivs /proc/$pid/status)"
check "the template is not a desktop" "cannot be used as a desktop" "$("$cv" exec template true 2>&1)"
check "the guest knows its generation id device" "VMGENCTR" "$("$cv" exec a 'ls /sys/bus/acpi/devices/')"
ged=$("$cv" exec a 'grep -i ged /proc/interrupts')
case "$ged" in *" 0 "*"0 "*|"") bad "the copy was not told it is a copy: '$ged'" ;; *) ok "a copy is told it is a copy before it runs (kernel reseeds its randomness)" ;; esac

check "a desktop is sealed and cannot be copied" "sealed" "$("$B/bunshin-vmm" ctl a CLONE zz 2>&1)"
check "an agent cannot type a key into a desktop" "looks like a private key or an API key" "$("$cv" type a "sk-$(printf 'a1B%.0s' 1 2 3 4 5 6 7 8 9 10 11 12)" 2>&1)"
check "nor pass one in a command" "looks like a private key" "$("$cv" exec a 'echo ghp_abcdefghijklmnopqrstuvwxyz0123456789' 2>&1)"

echo "screen, mouse and keyboard"
"$cv" click a 300 200 >/dev/null; "$cv" type a 'Hi, Colibrì €' >/dev/null; "$cv" key a ctrl+l Return >/dev/null
log=$("$cv" exec a 'cat /tmp/xclient.log' | grep down | tr '\n' ' ')
check "click lands where asked" "button down 1 at 300 200" "$log"
check "capital letters use shift" "key down 0xffe1 key down 0x48 key down 0x69" "$log"
check "accented letters and symbols arrive" "key down 0xec key down 0x20 key down 0x10020ac" "$log"
check "shortcuts press modifiers first" "key down 0xffe3 key down 0x6c key down 0xff0d" "$log"
check "pointer position" '"x": 300, "y": 200' "$("$cv" cursor a)"
"$cv" drag a 100 100 500 400 >/dev/null
check "drag ends where asked" '"x": 500, "y": 400' "$("$cv" cursor a)"
"$cv" screenshot a -o "$BUNSHIN_HOME/a.png" >/dev/null
check "screenshot is a 1280x800 PNG" "PNG image data, 1280 x 800" "$(file "$BUNSHIN_HOME/a.png")"
check "a command's exit code comes back" "7" "$("$cv" exec a 'exit 7'; echo $?)"
check "unknown desktop is refused clearly" "no desktop named" "$("$cv" click nope 1 1 2>&1)"
check "a point off the screen is refused" "outside the 1280x800 screen" "$("$cv" click a 5000 10 2>&1)"

echo "pause and wake"
t0=$(date +%s%N); "$cv" pause b >/dev/null; t1=$(date +%s%N)
check "paused desktop is listed as paused" "paused" "$("$cv" list | grep '^b ')"
t1=$(date +%s%N)
check "an action wakes it, memory intact" "b" "$("$cv" exec b hostname)"
t2=$(date +%s%N)
echo "        wake and run a command: $(( (t2 - t1) / 1000000 )) ms, counting the start of the command line tool"
out=$("$cv" create d 2>&1); "$cv" exec d 'echo from-d > /root/x' >/dev/null
check "copies can still be made after pausing" "desktop d is running" "$out"

echo "network"
mkdir -p "$BUNSHIN_HOME/www"; echo 'hello from the host' > "$BUNSHIN_HOME/www/index.html"
(cd "$BUNSHIN_HOME/www" && exec python3 -m http.server 18765 --bind 127.0.0.1 >/dev/null 2>&1) &
web=$!
sleep 0.7
C='curl -s -m 5 --noproxy "" -x http://127.0.0.1:3128'
check "a page through the proxy" "hello from the host" "$("$cv" exec a "$C http://127.0.0.1:18765/")"
check "a tunnel through the proxy" "hello from the host" "$("$cv" exec a "$C -p http://127.0.0.1:18765/")"
check "thirty requests at once" "30" "$("$cv" exec a "for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30; do $C http://127.0.0.1:18765/ & done | grep -c hello")"
check "tunnels go to web ports only" "403" "$("$cv" exec a "$C -p -o /dev/null -w '%{http_connect}' http://127.0.0.1:25/")"
check "a name that is not a name is refused" "invalid desktop name" "$("$cv" exec ../../etc true 2>&1)"
check "a denied site is refused" "not allowed to reach blocked.test" "$("$cv" exec a "$C http://blocked.test/")"
"$cv" daemon stop >/dev/null
check "local addresses are closed by default" "closed to machines" "$(BUNSHIN_PRIVATE=0 "$cv" exec a "$C http://127.0.0.1:18765/")"
"$cv" daemon stop >/dev/null
check "in ask mode a new site waits for approval" "waiting for approval" "$(BUNSHIN_NET=ask BUNSHIN_PRIVATE=1 "$cv" exec a "$C http://127.0.0.1:18765/")"
check "the waiting site is listed" "waiting (1): 127.0.0.1" "$("$cv" allow)"
"$cv" allow 127.0.0.1 >/dev/null
check "once allowed it is reached" "hello from the host" "$("$cv" exec a "$C http://127.0.0.1:18765/")"
"$cv" daemon stop >/dev/null
check "and it is remembered" "hello from the host" "$(BUNSHIN_NET=ask BUNSHIN_PRIVATE=1 "$cv" exec a "$C http://127.0.0.1:18765/")"
"$cv" daemon stop >/dev/null
check "a restarted daemon finds its desktops" "a " "$("$cv" list | grep '^a ')"

echo "MCP"
mcp() { printf '%s\n' "$@" | "$cv" mcp; }
out=$(mcp '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}' \
	'{"jsonrpc":"2.0","method":"notifications/initialized"}' '{"jsonrpc":"2.0","id":2,"method":"tools/list"}')
check "initialize answers" '"serverInfo"' "$out"
check "fifteen tools are listed" "15" "$(echo "$out" | grep -o '"inputSchema"' | wc -l)"
out=$(mcp '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"click","arguments":{"desktop":"a","x":640,"y":400}}}')
check "an action returns a screenshot" '"mimeType":"image/png"' "$out"
out=$(mcp '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"fleet_status","arguments":{}}}')
check "fleet_status reports room" 'more_fit' "$out"
out=$(mcp '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"click","arguments":{"desktop":"zzz","x":1,"y":1}}}')
check "tool errors are marked as errors" '"isError":true' "$out"
export BUNSHIN_MCP_TOKEN=test-token
url=$("$cv" mcp --http 127.0.0.1:17400 | grep -o 'http://[^ ]*')
check "HTTP endpoint needs the token" "401" "$(curl -s -m 5 -o /dev/null -w '%{http_code}' -X POST "$url" -d '{}')"
check "HTTP endpoint answers with the token" '"tools"' "$(curl -s -m 5 -X POST "$url" -H 'Authorization: Bearer test-token' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}')"

echo "console"
curl_c() { curl -s -m 5 -b "$BUNSHIN_HOME/jar" -c "$BUNSHIN_HOME/jar" "$@"; }
link=$("$cv" console --addr 127.0.0.1:17300 | grep -o 'http://[^ ]*'); base=${link%%/?token=*}
check "the console refuses visitors without the link" "401" "$(curl -s -m 5 -o /dev/null -w '%{http_code}' "$base/api/state")"
curl_c -o /dev/null -L "$link"
check "the console lists desktops" '"name":"a"' "$(curl_c "$base/api/state")"
check "live picture is a JPEG" "JPEG image data" "$(curl_c "$base/api/screen/a" | file -)"
check "input is refused before taking control" "409" "$(curl_c -o /dev/null -w '%{http_code}' -X POST "$base/api/input/a" -d '[{"t":"move","x":10,"y":10}]')"
curl_c -X POST "$base/api/control/a" -d '{"on":true}'
check "a person's input goes through" "204" "$(curl_c -o /dev/null -w '%{http_code}' -X POST "$base/api/input/a" -d '[{"t":"move","x":77,"y":88}]')"
check "and moves the pointer" '"x": 77, "y": 88' "$("$cv" cursor a)"
check "agents are held back meanwhile" "a person has taken control" "$("$cv" click a 5 5 2>&1)"
curl_c -X POST "$base/api/control/a" -d '{"on":false}'
check "and let in again afterwards" "click (5, 5) done" "$("$cv" click a 5 5 2>&1)"
check "another site cannot drive the console" "403" "$(curl_c -o /dev/null -w '%{http_code}' -H 'Origin: http://evil.test' -X POST "$base/api/control/a" -d '{"on":true}')"

echo "memory given back"
"$cv" exec c 'head -c 120000000 /dev/urandom > /tmp/big' >/dev/null
mem() { "$cv" list | awk '$1=="c"{print $3}'; }
"$cv" list >/dev/null; full=$(mem)
"$cv" exec c 'rm /tmp/big' >/dev/null; sleep 5
empty=$(mem)
[ "$full" -gt 100 ] && [ "$empty" -lt $((full / 3)) ] && ok "memory freed in the desktop returns to the host ($full MB, then $empty MB)" \
	|| bad "memory was not given back: $full MB, then $empty MB"

echo "stop to disk and start again"
"$cv" exec c 'echo kept > /root/note; (i=0; while true; do i=$((i+1)); echo $i > /tmp/count; sleep 0.2; done) >/dev/null 2>&1 &' >/dev/null
sleep 1; before=$("$cv" exec c 'cat /tmp/count')
check "stop saves the desktop" "is stopped (saved in" "$("$cv" stop c 2>&1)"
check "the saved desktop is encrypted on disk" "BUNSHIN-SEALED1" "$(head -c 15 "$BUNSHIN_HOME/saved/c.cvm")"
check "and nothing of it is left among the running machines" "0" "$(ls "$BUNSHIN_HOME/vms/" | grep -c '^c$')"
"$cv" daemon stop >/dev/null
check "the wrong passphrase does not open it" "wrong passphrase" "$(BUNSHIN_SAVE_KEY=nope "$cv" exec c true 2>&1)"
"$cv" daemon stop >/dev/null
check "a stopped desktop is listed, on disk" "stopped" "$("$cv" list | grep '^c ')"
check "and its machine is gone" "no running machine" "$("$B/bunshin-vmm" ctl c STATUS 2>&1)"
t1=$(date +%s%N)
check "an action starts it again, files intact" "kept" "$("$cv" exec c 'cat /root/note')"
t2=$(date +%s%N)
after=$("$cv" exec c 'sleep 0.5; cat /tmp/count')
[ "$after" -gt "$before" ] && ok "programs carry on from where they were (count $before, then $after)" || bad "count did not go on: $before then $after"
echo "        start from disk and run a command: $(( (t2 - t1) / 1000000 )) ms"
now=$(date +%s); guest=$("$cv" exec c 'date +%s')
[ $((guest - now)) -lt 3 ] && [ $((now - guest)) -lt 3 ] && ok "its clock is right after the start" || bad "clock is off by $((guest - now)) s"
"$cv" click c 20 20 >/dev/null
check "its screen and pointer still work" '"x": 20, "y": 20' "$("$cv" cursor c)"
check "start_desktop on a stopped desktop" "is running" "$("$cv" stop c >/dev/null 2>&1; "$cv" start c 2>&1)"

echo "Cua-compatible server"
out=$("$cv" cua-server --addr 127.0.0.1:18000 --token cua-token); cua=http://127.0.0.1:18000
check "it prints the variables to set" "CUA_API_KEY=cua-token" "$out"
cmd() { curl -s -m 20 -X POST "$cua/cmd" -H 'X-API-Key: cua-token' -H "X-Container-Name: ${3:-a}" -d "{\"command\":\"$1\",\"params\":$2}"; }
check "no key, no entry" "401" "$(curl -s -m 5 -o /dev/null -w '%{http_code}' -X POST "$cua/cmd" -d '{"command":"version"}')"
check "answers are one data frame" 'data: {' "$(cmd version '{}')"
check "click and cursor" '"position":{"x":111,"y":222}' "$(cmd left_click '{"x":111,"y":222}' >/dev/null; cmd get_cursor_position '{}')"
check "screenshot as base64 PNG" '"image_data":"iVBOR' "$(cmd screenshot '{}' | cut -c1-80)"
check "run_command" '"return_code":3' "$(cmd run_command '{"command":"echo out; exit 3"}')"
check "files" '"content":"hello cua"' "$(cmd write_text '{"path":"/tmp/x/y.txt","content":"hello cua"}' >/dev/null; cmd read_text '{"path":"/tmp/x/y.txt"}')"
check "list_dir" '"files":["y.txt"]' "$(cmd list_dir '{"path":"/tmp/x"}')"
check "hotkey" '"success":true' "$(cmd hotkey '{"keys":["ctrl","a"]}')"
check "an unknown desktop fails by name" 'no desktop named' "$(cmd version2 '{}' zz; cmd get_screen_size '{}' zz)"
vm=$(curl -s -m 20 -X POST "$cua/v1/vms" -H 'Authorization: Bearer cua-token' -d '{"os":"linux"}')
check "POST /v1/vms creates a desktop" '"status":"running"' "$vm"
cname=$(echo "$vm" | sed 's/.*"name":"\([^"]*\)".*/\1/')
check "and DELETE removes it" '"status":"deleted"' "$(curl -s -m 20 -X DELETE "$cua/v1/vms/$cname" -H 'Authorization: Bearer cua-token')"

echo "connecting agents"
fake="$BUNSHIN_HOME/fakehome"; mkdir -p "$fake/.codex" "$fake/.pi/agent"; echo 'model = "x"' > "$fake/.codex/config.toml"
HOME="$fake" WSL_DISTRO_NAME= "$cv" connect codex pi skill >/dev/null
check "Codex gets its table" '[mcp_servers.bunshin]' "$(cat "$fake/.codex/config.toml")"
check "pi gets its entry" '"bunshin"' "$(cat "$fake/.pi/agent/mcp.json")"
check "the skill is installed" 'bunshin desktops' "$(cat "$fake/.agents/skills/bunshin-desktops/SKILL.md")"
link=$("$cv" console --addr 127.0.0.1:17300 | grep -o 'http://[^ ]*'); curl_c -o /dev/null -L "$link"   # the daemon was restarted above
check "a console link works only once" "401" "$(curl -s -m 5 -o /dev/null -w '%{http_code}' "$link")"
check "the console lists agents" '"id":"codex"' "$(HOME="$fake" curl_c "$base/api/agents")"
HOME="$fake" WSL_DISTRO_NAME= "$cv" disconnect codex >/dev/null
check "disconnect leaves the rest of the file" 'model = "x"' "$(cat "$fake/.codex/config.toml")"

echo "cleaning up"
check "delete" "desktop a is deleted" "$("$cv" rm a 2>&1)"
check "status counts what is left" "running" "$("$cv" status)"
echo
[ "$fails" -eq 0 ] && echo "all checks passed" || echo "$fails checks FAILED"
exit "$fails"
