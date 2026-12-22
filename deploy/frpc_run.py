"""Keep the access token out of journald, even if the vendor client prints it."""

import os
import subprocess
import sys


def forward(source, destination, token):
    limit = 4096
    while line := source.readline(limit + 1):
        if len(line) > limit:
            while not line.endswith(b"\n") and (line := source.readline(limit + 1)):
                pass
            destination.write("（过长日志已省略）\n".encode())
        else:
            destination.write(line.replace(token, b"[redacted]"))
        destination.flush()


def main():
    token = os.environ["NATFRP_TOKEN"].encode()
    if not token or not os.environ.get("NATFRP_TARGET"):
        return 1
    with subprocess.Popen(
        ["/usr/local/libexec/jz02-frpc", "-n", "--disable_log_color"],
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
    ) as process:
        forward(process.stdout, sys.stdout.buffer, token)
        return process.wait()


if __name__ == "__main__":
    sys.exit(main())
