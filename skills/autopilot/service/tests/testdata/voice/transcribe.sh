#!/bin/sh
# fake speech-to-text: the fake audio file holds its spoken words as text, so it prints its first line.
# It uses shell builtins only: the intake tests run with a PATH of fake tools.
IFS= read -r words < "$1" || [ -n "$words" ]
printf '%s\n' "$words"
