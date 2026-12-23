# Runs the tests of ./monitor as four processes side by side. Sourced by test.sh,
# in ./monitor. Kept to bash 3.2 for macOS, where it has not run yet: no wait -n,
# mapfile or associative array. Names everything monitor_parts_*.
#
# The package's tests run one after another, which would be about six hours. On
# 2026-12-23 they added up to 627 minutes in four parts of 157, 156, 156 and 158
# minutes, on one PostgreSQL and 24 busy CPUs. Each test has databases of its
# own, so the parts share the run's services.
#
# The first three parts are the longest tests, by name. The fourth leaves out
# those names and runs every other test, so a new test needs no entry here.

monitor_parts_1=(
    TestMigrationsSignalMergedCatalogUsesExactColumns
    TestMigrationsSourceGuardPublishedOwnerTransfers
    TestSnTopMigrationShapeFaultsReachSignal
    TestMigrationsSignalPartialIndexContractsExecuteExactGuards
    TestMigrationsCompetitionPostCloseRecoveryNativeFaultCustody
    TestMigrationsSettlementCompletionPublishedSchemaAndFaults
    TestMigrationsCryptoPaymentSchemaFaultsReachPublicSignal
    TestMigrationsNativeFeeSettlementSchemaFaultsReachSignal
    TestMigrationsNetworkWinbackOfferPublishedSchemaAndFaults
    TestMigrationsMainnetOriginalSchemaFaultsReachSignal
    TestMigrationsOutboxAndSearchOrderCatalogFaultsReachSignal
    TestMigrationsReengagementResultsDecisionMetricsPublishedSchemaAndFaults
    TestMigrationsVerifyRetentionSchemaFaultsReachPublicSignal
    TestMigrationsProviderWorkSessionPartitionedCatalog
)

monitor_parts_2=(
    TestMigrationsCurrentSuffixSchemaFaultsReachSignal
    TestMigrationsNativeFeeSettlementForeignKeyCustody
    TestMigrationsMainnetOriginalForeignKeyCustody
    TestPublishedMigrationMonitorExtenderArtifacts
    TestMigrationsAutomationSchemaFaultsReachSignal
    TestMigrationsSignalRejectsLookalikePlainOrderedIndexes
    TestMigrationsHotkeyWalletConsentCatalogFaultsReachSignal
    TestMigrationsCompetitionSuccessorPublishedSchemaAndFaults
    TestMigrationsPublicColumnsPreserveDynamicRowAndFaultVisibility
    TestMigrationsCompetitionFinalizationHoldNativeFaultCustody
    TestMigrationsOriginalCloseEvidenceCatalog
    TestSnTopMigrationMissingTablesReachSignal
    TestMigrationsSignalReportsMissingPublishedArtifacts614ThroughHead
    TestMigrationsSnowTwoMemberSuccessorPublishedSchemaAndFaults
)

monitor_parts_3=(
    TestMigrationsMainnetOriginalCatalogAcrossPublishedPrefixes
    TestMigrationsCurrentSuffixExactSchemaPrefixes
    TestPublishedMigrationMonitorCompetitionFunctionArtifacts
    TestMigrationsAutomation846FaultsFollowPublishedOwner
    TestMigrationsLagDriftPublishedSchemaAndFaults
    TestMigrationsCloseReportCatalog
    TestMigrationsContractPartitionedCatalog
    TestMigrationsTrustedInstrumentPublishedSchemaAndFaults
    TestMigrationsCurrentSuffixRecoveryMetadataFaultsReachSignal
    TestMigrationsDeletedNetworkPublishedSchemaAndFaults
    TestMigrationsVerifyCohortRollingPublishedSchemaAndFaults
    TestMigrationsOnboardingResultsDecisionMetricsPublishedSchemaAndFaults
    TestMigrationsSnowSuccessorPublishedSchemaAndFaults
    TestMigrationsPurchaseBindingCatalog
    TestMigrationsProductionBenefitPublishedPrefixesAndGuardFaults
)

# Four parts need eight CPUs, and a caller who selects tests or names an output
# file gets the one process these mean.
monitor_parts_apply() {
    local argument
    local cpu_count
    for argument in "$@"; do
        [[ "$argument" != -args && "$argument" != --args ]] || break
        [[ "$argument" == -* ]] || continue
        argument="${argument#-}"
        argument="${argument#-}"
        argument="${argument#test.}"
        case "${argument%%=*}" in
            run|skip|list|bench|fuzz|c|o|trace|outputdir|*profile) return 1 ;;
        esac
    done
    cpu_count="$(getconf _NPROCESSORS_ONLN)" || return 1
    [[ "$cpu_count" =~ ^[0-9]+$ && "$cpu_count" -ge 8 ]]
}

# The pattern of exactly the tests named.
monitor_parts_pattern() {
    local IFS='|'
    printf '^(%s)$' "$*"
}

# A name that is no test's, after a rename, or that is listed twice fails here
# with that name: its test would move to another part, or run twice.
monitor_parts_check_names() {
    local listing
    local name
    local status=0
    # in the background, where monitor_parts_end finds it after a signal
    go test -race -list '^Test' "$@" >profile/part.names </dev/null &
    wait "$!" || {
        status=$?
        cat profile/part.names
        return "$status"
    }
    listing="$(< profile/part.names)"
    while IFS= read -r name; do
        case $'\n'"$listing"$'\n' in
            *$'\n'"$name"$'\n'*) ;;
            *)
                echo "local/monitor-parts.sh: ./monitor has no test $name" >&2
                status=65
                ;;
        esac
    done < <(printf '%s\n' "${monitor_parts_1[@]}" "${monitor_parts_2[@]}" "${monitor_parts_3[@]}")
    while IFS= read -r name; do
        echo "local/monitor-parts.sh: $name is listed twice" >&2
        status=65
    done < <(printf '%s\n' "${monitor_parts_1[@]}" "${monitor_parts_2[@]}" "${monitor_parts_3[@]}" | LC_ALL=C sort | uniq -d)
    return "$status"
}

# Ends a process and its descendants. It is stopped first, so that it starts no
# other while they are looked up.
monitor_parts_end_tree() {
    local pid="$1"
    local child
    kill -STOP "$pid" 2>/dev/null || return 0
    for child in $(pgrep -P "$pid"); do
        monitor_parts_end_tree "$child"
    done
    kill -TERM "$pid" 2>/dev/null
    kill -CONT "$pid" 2>/dev/null
    return 0
}

# Ends every go command still running and waits for it. It stays until its
# children are gone, so that it closes its log with the package's line.
monitor_parts_end() {
    local pid
    local child
    local attempt
    for pid in $(jobs -p); do
        for ((attempt = 0; attempt < 50; attempt++)); do
            kill -0 "$pid" 2>/dev/null || break
            for child in $(pgrep -P "$pid"); do
                monitor_parts_end_tree "$child"
            done
            sleep 0.2
        done
        monitor_parts_end_tree "$pid"
        wait "$pid" 2>/dev/null
    done
}

# Prints the parts' logs, one whole part after another, the way test.sh prints a
# package's output.
monitor_parts_print() {
    local match="$1"
    local part
    local status=0
    for part in 1 2 3 4; do
        [[ -s "profile/part.$part.log" ]] || continue
        echo "test.sh: ./monitor, part $part of 4"
        grep --binary-files=text --line-buffered --color=always -e "^" -e "$match" "profile/part.$part.log" || {
            status=$?
            echo "test output filter failed with status $status (./monitor, part $part)" >&2
            break
        }
    done
    return "$status"
}

monitor_parts_interrupt() {
    trap '' HUP INT TERM
    monitor_parts_end
    monitor_parts_print "$2"
    exit "$1"
}

# monitor_parts_run MATCH GO_ARGUMENT...: the status is that of the first part
# to fail, which ends the others.
monitor_parts_run() {
    local match="$1"
    local part
    local index
    local running
    local part_status
    local status=0
    local selection
    local pids=()
    shift
    mkdir -p profile || return $?
    rm -f profile/part.[1-4].log || return $?
    trap 'monitor_parts_interrupt 129 "$match"' HUP
    trap 'monitor_parts_interrupt 130 "$match"' INT
    trap 'monitor_parts_interrupt 143 "$match"' TERM
    monitor_parts_check_names "$@" || return $?
    for part in 1 2 3 4; do
        case "$part" in
            1) selection=(-run "$(monitor_parts_pattern "${monitor_parts_1[@]}")") ;;
            2) selection=(-run "$(monitor_parts_pattern "${monitor_parts_2[@]}")") ;;
            3) selection=(-run "$(monitor_parts_pattern "${monitor_parts_3[@]}")") ;;
            4) selection=(-skip "$(monitor_parts_pattern "${monitor_parts_1[@]}" "${monitor_parts_2[@]}" "${monitor_parts_3[@]}")") ;;
        esac
        # -o /dev/null: a profile would else have each part write its test binary to
        # the same file here
        GORACE="log_path=profile/race.out halt_on_error=1" go test -timeout 0 -v -race -o /dev/null -cpuprofile "profile/cpu.$part" -memprofile "profile/memory.$part" "${selection[@]}" "$@" >"profile/part.$part.log" 2>&1 </dev/null &
        pids+=("$!")
    done
    echo "test.sh: ./monitor runs in 4 parts, printed when all have ended; until then in $PWD/profile/part.*.log"
    running=4
    while [[ "$running" -gt 0 && "$status" -eq 0 ]]; do
        sleep 1
        for ((index = 0; index < 4; index++)); do
            [[ -n "${pids[index]}" ]] || continue
            ! kill -0 "${pids[index]}" 2>/dev/null || continue
            wait "${pids[index]}"
            part_status=$?
            pids[index]=""
            running=$((running - 1))
            if [[ "$part_status" -ne 0 && "$status" -eq 0 ]]; then
                status="$part_status"
                echo "test.sh: ./monitor, part $((index + 1)) of 4 failed with status $status; ending the others" >&2
            fi
        done
    done
    monitor_parts_end
    trap - HUP INT TERM
    monitor_parts_print "$match" || return $?
    return "$status"
}
