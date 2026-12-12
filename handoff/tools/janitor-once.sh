#!/bin/bash
# One pass of the disk janitor (run at each hourly check-in): trims stale Go build-cache entries and old test temp dirs.
C=/home/user/.gocache-gates
find "$C" -type f \( -name '*-a' -o -name '*-d' \) -mmin +150 -delete 2>/dev/null
find /tmp -maxdepth 1 \( -name 'Test*' -o -name 'aistudio2api-*-test-*' -o -name 'go-build*' \) -mmin +90 -exec rm -rf {} + 2>/dev/null
a=$(df -BG --output=avail / | tail -1 | tr -dc 0-9)
if [ "$a" -lt 15 ]; then find "$C" -type f \( -name '*-a' -o -name '*-d' \) -mmin +70 -delete 2>/dev/null; a=$(df -BG --output=avail / | tail -1 | tr -dc 0-9); fi
echo "$(date -u +%H:%M) once avail=${a}G cache=$(du -sh $C 2>/dev/null | cut -f1)" | tee -a /home/user/claude-work/logs/janitor.log
