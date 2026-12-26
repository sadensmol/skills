#!/bin/sh
# fake WAV to Ogg/Opus converter: it writes OggS and the first line of the WAV file of its first argument into the
# file of its second, so a test can tell which answer was converted. It uses shell builtins only.
IFS= read -r wav < "$1" || [ -n "$wav" ]
printf 'OggS%s' "$wav" > "$2"
