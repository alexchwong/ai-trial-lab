#!/usr/local/bin/python3
import os
import re
import sys

args = sys.argv[1:]
env = os.environ.copy()
env["HTTP_PROXY"] = "http://atl-egress:3128"
env["HTTPS_PROXY"] = "http://atl-egress:3128"
env["http_proxy"] = env["HTTP_PROXY"]
env["https_proxy"] = env["HTTPS_PROXY"]
env["MISE_SAFE"] = "1"
env["MISE_PARANOID"] = "1"
env.pop("GITHUB_TOKEN", None)
if (
    len(args) == 2
    and args[0] in {"latest", "ls-remote"}
    and re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._:+/@~^<>=,*-]{0,199}", args[1])
):
    env["MISE_NO_CONFIG"] = "1"
elif len(args) != 5 or args[0] != "--cd" or args[2:] != ["list", "--current", "--json"]:
    raise SystemExit("Only Railpack's pinned Mise inspection commands are admitted")
os.execve("/usr/local/bin/mise", ["/usr/local/bin/mise", *args], env)
