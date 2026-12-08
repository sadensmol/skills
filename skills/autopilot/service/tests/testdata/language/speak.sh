#!/bin/sh
# fake text-to-speech: it writes a WAV header, the language it was told and the text it read on stdin into the file
# of its first argument, so a test can tell in which language which text was spoken.
# It uses shell builtins only: the intake tests run with a PATH of fake tools.
text=""
while IFS= read -r line || [ -n "$line" ]; do
  text="$text$line"
done
printf 'RIFF0000WAVElang=%s;text=%s' "$AUTOPILOT_VOICE_LANGUAGE" "$text" > "$1"
