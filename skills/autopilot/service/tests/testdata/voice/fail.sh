#!/bin/sh
# fake speech command that breaks: it names the reason on stderr and exits non-zero.
echo "loading the speech model" >&2
echo "model file is corrupt" >&2
exit 3
