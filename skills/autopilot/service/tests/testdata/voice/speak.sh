#!/bin/sh
# fake text-to-speech: it writes a WAV header and the text it read on stdin into the file of its first argument,
# so a test can tell which text was spoken.
text=""
while IFS= read -r line || [ -n "$line" ]; do
  text="$text$line"
done
printf 'RIFF0000WAVEfmt %s' "$text" > "$1"
