#!/bin/sh
# rcS lists this vendor name before mounting the overlay. Do not use $0:
# some stock rcS implementations source .sh hooks in a subshell.
if [ -x /etc/init.d/S99capsulad.sh ]; then
    /etc/init.d/S99capsulad.sh "${1:-start}"
else
    if [ -f /data/capsulad/vendor-init/S99sysmon.sh ]; then
        sh /data/capsulad/vendor-init/S99sysmon.sh "${1:-start}"
    else
        echo 'capsulad: canonical service and preserved vendor supervisor are missing' >&2
        exit 1
    fi
fi
