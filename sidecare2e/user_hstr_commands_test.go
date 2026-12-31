//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// One command of ur as its help shows it, and the typed tool it stands for.
type hstr17Command struct {
	line string
	tool string
}

// The commands of DESIGN-COMPUTE §42.7, in the order ur help lists them.
var hstr17Commands = []*hstr17Command{
	{line: "ur rg [options] <pattern> [path]", tool: "rg"},
	{line: "ur grep [-inF] <pattern> [path]", tool: "grep"},
	{line: "ur find <glob or words> [--path <path>]", tool: "find"},
	{line: "ur ls [path]", tool: "ls"},
	{line: "ur open <path or words>", tool: "find"},
	{line: "ur search <words>", tool: "search"},
	{line: "ur evs read <path>", tool: "evs_read"},
	{line: "ur evs list <path>", tool: "evs_list"},
	{line: "ur evs history <path>", tool: "evs_history"},
	{line: "ur evs write <path> [--base-version <n>] (contents in stdin)", tool: "evs_write"},
	{line: "ur evs delete <path> --base-version <n>", tool: "evs_delete"},
	{line: "ur record query <log>", tool: "record_query"},
	{line: "ur record append <kind> (text in stdin)", tool: "record_append"},
	{line: "ur mail list [--unread] [--alias <address>]", tool: "mail_list"},
	{line: "ur mail read <id>", tool: "mail_read"},
	{line: "ur calendar list --from <time> --to <time>", tool: "calendar_list"},
	{line: "ur web-search <query>... [--objective <text>] [--mode <mode>]", tool: "web_search"},
	{line: "ur git <subcommand> [arguments]", tool: "git"},
	{line: "ur threads [--where <place>]", tool: "threads_list"},
	{line: "ur models show <name>", tool: "models_list"},
	{line: "ur models [--filter <provider|local|tee>]", tool: "models_list"},
	{line: "ur compute status", tool: "compute_balance"},
	{line: "ur compute spend", tool: "compute_spend"},
	{line: "ur agents ls [--retired]", tool: "agent_list"},
	{line: "ur agents find <task>", tool: "agent_find"},
	{line: "ur agents inbox", tool: "agent_inbox"},
	{line: "ur agents summary <text>", tool: "agent_summary"},
	{line: "ur agents register [<name>]", tool: "agent_register"},
	{line: "ur agents close <thread>", tool: "agent_close"},
	{line: "ur agents wait <agent>", tool: "agent_wait"},
	{line: "ur agents stop <agent>", tool: "agent_stop"},
	{line: "ur harness ls [--enclave <name>] [--live] [--untrusted <withhold|include>]", tool: "harness_list"},
	{line: "ur harness models [<model>]", tool: "harness_models"},
	{line: "ur harness runs [--agent <label or id>] [--size]", tool: "harness_runs"},
	{line: "ur listeners", tool: "listeners_list"},
	{line: "ur connections ls", tool: "connections_list"},
	{line: "ur jobs read <id> [--from <line>] [--lines <count>]", tool: "job_read"},
	{line: "ur jobs wait <id>... --mode <any|all> --timeout-ms <n>", tool: "job_wait"},
	{line: "ur jobs stop <id>", tool: "job_stop"},
	{line: "ur result read <id>", tool: "result_read"},
	{line: "ur skills read <name>", tool: "skill_read"},
	{line: "ur memory note <text> --why <reason> --how <application> --source <id|latest>", tool: "memory_note"},
	{line: "ur mentor ask <question>", tool: "mentor_ask"},
	{line: "ur support ls", tool: "support_list"},
	{line: "ur support read <entry>", tool: "support_read"},
}
