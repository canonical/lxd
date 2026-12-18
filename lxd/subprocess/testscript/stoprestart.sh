#!/bin/sh
# The test releases the restarted process once it has exercised Stop and Restart.
while [ ! -f "$1" ]; do
    sleep 0.05
done
