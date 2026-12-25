# Who may enroll devices at this api (sidecar DESIGN.md §7.4; owner decisions 45,
# 328 and 1300), one word:
#   closed  only the networks in sidecar.yml's preview_networks
#   open    every network: the api is built with the tag sidecar_stage2
# It turns open once the desktop apps and the browser extension of D-SDK-11 are
# out, and never back. check-enrollment.sh holds each built program to this line.
API_ENROLLMENT := closed
