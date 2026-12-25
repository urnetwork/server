# Runs the tests of ./monitor, and those of ./model, as four processes side by
# side. Sourced by test.sh, in the package. Kept to bash 3.2 for macOS, where it
# has not run yet: no wait -n, mapfile or associative array. Names everything
# test_parts_*.
#
# A package's tests run one after another, which would be about six hours for
# ./monitor and 200 minutes for ./model. Each test has databases of its own, so
# the parts share the run's services.
#
# The fourth part runs every test that the first three don't select, so a new
# test needs no entry here.
#
# The first failure ends the other parts. With URNETWORK_TEST_ALL_PARTS=1 they run
# to their end, for a run that wants every result; the run fails all the same.

# ./monitor: the longest tests by name. On 2026-12-23 the parts added up to 627
# minutes, 157, 156, 156 and 158, on one PostgreSQL and 24 busy CPUs.
test_parts_monitor_1=(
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

test_parts_monitor_2=(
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

test_parts_monitor_3=(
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

# ./model: the first letter after Test. Its longest test takes under seven
# minutes, so no test is placed by name. On 2026-12-23 the parts took 43, 61, 62
# and 48 minutes, while a one-process run of the same tests went on beside them.
test_parts_model=('^Test[CF]' '^Test[PS]' '^Test[RUV]')

# test_parts_apply PACKAGE GO_ARGUMENT...: whether the package runs in parts. Four
# parts need eight CPUs, and a caller who selects tests or names an output file
# gets the one process these mean.
test_parts_apply() {
    local argument
    local cpu_count
    test_parts_package="$1"
    test_parts_names=()
    case "$test_parts_package" in
        ./monitor)
            test_parts_names=("${test_parts_monitor_1[@]}" "${test_parts_monitor_2[@]}" "${test_parts_monitor_3[@]}")
            test_parts_patterns=(
                "$(test_parts_pattern "${test_parts_monitor_1[@]}")"
                "$(test_parts_pattern "${test_parts_monitor_2[@]}")"
                "$(test_parts_pattern "${test_parts_monitor_3[@]}")"
            )
            ;;
        ./model) test_parts_patterns=("${test_parts_model[@]}") ;;
        *) return 1 ;;
    esac
    shift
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
test_parts_pattern() {
    local IFS='|'
    printf '^(%s)$' "$*"
}

# Builds the package's tests, once for all parts. A name that is no test's, after
# a rename, or that is listed twice fails here with that name: its test would move
# to another part, or run twice.
test_parts_check_names() {
    local listing
    local name
    local status=0
    # in the background, where test_parts_end finds it after a signal
    go test -race -list '^Test' "$@" >profile/part.names </dev/null &
    wait "$!" || {
        status=$?
        cat profile/part.names
        return "$status"
    }
    listing="$(< profile/part.names)"
    while IFS= read -r name; do
        [[ -n "$name" ]] || continue
        case $'\n'"$listing"$'\n' in
            *$'\n'"$name"$'\n'*) ;;
            *)
                echo "local/test-parts.sh: $test_parts_package has no test $name" >&2
                status=65
                ;;
        esac
    done < <(printf '%s\n' "${test_parts_names[@]}")
    while IFS= read -r name; do
        echo "local/test-parts.sh: $name is listed twice" >&2
        status=65
    done < <(printf '%s\n' "${test_parts_names[@]}" | LC_ALL=C sort | uniq -d)
    return "$status"
}

# Ends a process and its descendants. It is stopped first, so that it starts no
# other while they are looked up.
test_parts_end_tree() {
    local pid="$1"
    local child
    kill -STOP "$pid" 2>/dev/null || return 0
    for child in $(pgrep -P "$pid"); do
        test_parts_end_tree "$child"
    done
    kill -TERM "$pid" 2>/dev/null
    kill -CONT "$pid" 2>/dev/null
    return 0
}

# Ends every go command still running and waits for it. It stays until its
# children are gone, so that it closes its log with the package's line.
test_parts_end() {
    local pid
    local child
    local attempt
    for pid in $(jobs -p); do
        for ((attempt = 0; attempt < 50; attempt++)); do
            kill -0 "$pid" 2>/dev/null || break
            for child in $(pgrep -P "$pid"); do
                test_parts_end_tree "$child"
            done
            sleep 0.2
        done
        test_parts_end_tree "$pid"
        wait "$pid" 2>/dev/null
    done
}

# Prints the parts' logs, one whole part after another, the way test.sh prints a
# package's output.
test_parts_print() {
    local match="$1"
    local part
    local status=0
    for part in 1 2 3 4; do
        [[ -s "profile/part.$part.log" ]] || continue
        echo "test.sh: $test_parts_package, part $part of 4"
        grep --binary-files=text --line-buffered --color=always -e "^" -e "$match" "profile/part.$part.log" || {
            status=$?
            echo "test output filter failed with status $status ($test_parts_package, part $part)" >&2
            break
        }
    done
    return "$status"
}

test_parts_interrupt() {
    trap '' HUP INT TERM
    test_parts_end
    test_parts_print "$2"
    exit "$1"
}

# test_parts_run MATCH GO_ARGUMENT..., after test_parts_apply: the status is that of the first part
# to fail, which ends the others.
test_parts_run() {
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
    trap 'test_parts_interrupt 129 "$match"' HUP
    trap 'test_parts_interrupt 130 "$match"' INT
    trap 'test_parts_interrupt 143 "$match"' TERM
    test_parts_check_names "$@" || return $?
    for part in 1 2 3 4; do
        case "$part" in
            4) selection=(-skip "${test_parts_patterns[0]}|${test_parts_patterns[1]}|${test_parts_patterns[2]}") ;;
            *) selection=(-run "${test_parts_patterns[part - 1]}") ;;
        esac
        # -o /dev/null: a profile would else have each part write its test binary to
        # the same file here. test.sh's own -skip in package_args stays in the first
        # three parts; those tests are in one of them, which the fourth leaves out.
        GORACE="log_path=profile/race.out halt_on_error=1" go test -timeout 0 -v -race -o /dev/null -cpuprofile "profile/cpu.$part" -memprofile "profile/memory.$part" "${package_args[@]}" "${selection[@]}" "$@" >"profile/part.$part.log" 2>&1 </dev/null &
        pids+=("$!")
    done
    echo "test.sh: $test_parts_package runs in 4 parts, printed when all have ended; until then in $PWD/profile/part.*.log"
    running=4
    while [[ "$running" -gt 0 && ( "$status" -eq 0 || "${URNETWORK_TEST_ALL_PARTS:-}" == 1 ) ]]; do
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
                echo "test.sh: $test_parts_package, part $((index + 1)) of 4 failed with status $status" >&2
            fi
        done
    done
    [[ "$running" -eq 0 ]] || echo "test.sh: $test_parts_package, ending the other parts" >&2
    test_parts_end
    trap - HUP INT TERM
    test_parts_print "$match" || return $?
    return "$status"
}
