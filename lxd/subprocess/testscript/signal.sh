#!/bin/sh
trap 'echo "Called with SIGHUP"' HUP
trap 'echo "Called with SIGUSR1"; exit 1' USR1
echo "Ready"
while :; do
    read -r _ || :
done
