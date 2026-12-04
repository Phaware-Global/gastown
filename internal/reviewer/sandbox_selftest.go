package reviewer

// SandboxSelftest is a command that checks, from inside the sandbox, that it is
// closed. It exits 0 when it is.
var SandboxSelftest = []string{"sh", "-c", `f=0
[ "$(tail -n +2 /proc/net/route | wc -l)" = 0 ] || { echo "selftest: FAIL the container has an IPv4 route"; f=1; }
( : > /etc/gt-selftest ) 2>/dev/null && { echo "selftest: FAIL root filesystem writable"; f=1; }
( : > /src/gt-selftest ) 2>/dev/null && { echo "selftest: FAIL checkout writable"; f=1; }
[ -z "$(env | grep -i -E 'token|secret|password|ssh_auth')" ] || { echo "selftest: FAIL secret-like variable"; f=1; }
[ "$(id -u)" = 65532 ] || { echo "selftest: FAIL running as uid $(id -u)"; f=1; }
[ ! -e /var/run/docker.sock ] || { echo "selftest: FAIL docker socket present"; f=1; }
[ "$f" = 0 ] && echo "selftest: ok"
exit $f`}
