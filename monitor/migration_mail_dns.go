// Register mail DNS schema checks only for builds that carry the corresponding migration.
package monitor

import "github.com/urnetwork/server"

// The pending mail DNS group publishes one contract at its terminal marker.
// Earlier schemas and release binaries have no dependency on the new tables.
func mailDnsMigrationContracts() []snMainnetMigrationContract {
	version := server.SidecarMailDnsMigrationVersion()
	if version == 0 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "mail DNS records and managed DMARC sources",
			migrationFp2Table("mail_dns_check"),
			snMainnetMigrationColumns("mail_dns_check",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "domain", kind: "character varying(253)", notNull: true},
				snMainnetMigrationColumn{name: "owner", kind: "character varying(256)", notNull: true},
				snMainnetMigrationColumn{name: "rrtype", kind: "character varying(16)", notNull: true},
				snMainnetMigrationColumn{name: "kind", kind: "character varying(16)", notNull: true},
				snMainnetMigrationColumn{name: "state", kind: "character varying(16)", notNull: true},
				snMainnetMigrationColumn{name: "reason", kind: "character varying(64)", notNull: true},
				snMainnetMigrationColumn{name: "want", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "have", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "first_fail_time", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "last_check_time", kind: "timestamp without time zone", notNull: true},
				snMainnetMigrationColumn{name: "last_pass_time", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "fail_count", kind: "integer", notNull: true},
				snMainnetMigrationColumn{name: "fixed_time", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "fixed_by", kind: "character varying(8)"},
				snMainnetMigrationColumn{name: "grace_until", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "cache_seconds", kind: "integer", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "depart_time", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "repair_kind", kind: "character varying(32)"},
				snMainnetMigrationColumn{name: "repair_pass", kind: "timestamp without time zone"},
			),
			snMainnetMigrationConstraints("mail_dns_check", "PRIMARY KEY (network_id, domain, owner, rrtype)"),
			migrationFp2Table("smtp_dmarc_source"),
			snMainnetMigrationColumns("smtp_dmarc_source",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "domain", kind: "character varying(253)", notNull: true},
				snMainnetMigrationColumn{name: "day", kind: "date", notNull: true},
				snMainnetMigrationColumn{name: "reporter", kind: "character varying(253)", notNull: true},
				snMainnetMigrationColumn{name: "source_prefix", kind: "cidr", notNull: true},
				snMainnetMigrationColumn{name: "dmarc_pass", kind: "boolean", notNull: true},
				snMainnetMigrationColumn{name: "dkim_pass", kind: "boolean", notNull: true},
				snMainnetMigrationColumn{name: "spf_pass", kind: "boolean", notNull: true},
				snMainnetMigrationColumn{name: "override_reason", kind: "character varying(32)", notNull: true},
				snMainnetMigrationColumn{name: "message_count", kind: "bigint", notNull: true},
			),
			snMainnetMigrationConstraints("smtp_dmarc_source", "PRIMARY KEY (network_id, domain, day, reporter, source_prefix, dmarc_pass, dkim_pass, spf_pass, override_reason)"),
			snMainnetMigrationColumns("network_domain",
				snMainnetMigrationColumn{name: "mail_delegation", kind: "character varying(16)"},
				snMainnetMigrationColumn{name: "mail_delegation_time", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "dns_provider_id", kind: "character varying(253)"},
				snMainnetMigrationColumn{name: "dmarc_management", kind: "character varying(16)"},
				snMainnetMigrationColumn{name: "dmarc_floor", kind: "text"},
				snMainnetMigrationColumn{name: "dmarc_step", kind: "text"},
				snMainnetMigrationColumn{name: "dmarc_since", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "dmarc_hold", kind: "character varying(128)"},
				snMainnetMigrationColumn{name: "mail_poll_until", kind: "timestamp without time zone"},
			),
			snMainnetMigrationColumns("network_dns_zone",
				snMainnetMigrationColumn{name: "mail_records_due", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "mail_records_request", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "mail_records_backfilled", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "mail_policy_change", kind: "timestamp without time zone"},
			),
			migrationFp2Index("mail_dns_check", "mail_dns_check_depart", "depart_time, network_id, domain", "(depart_time IS NOT NULL)", false),
			migrationFp2Index("mail_dns_check", "mail_dns_check_repairs", "repair_pass, repair_kind, network_id", "(repair_kind IS NOT NULL)", false),
			migrationFp2Index("smtp_dmarc_source", "smtp_dmarc_source_age", "day, network_id", "", false),
			migrationFp2Index("network_dns_zone", "network_dns_zone_records_due", "mail_records_due, network_id, root", "", false),
			migrationFp2Index("network_dns_zone", "network_dns_zone_records_backfill", "network_id, root", "(mail_records_backfilled IS NULL)", false),
		)}
}

// Require the reserved policy fields only after their own pending marker.
func mailPolicyMigrationContracts() []snMainnetMigrationContract {
	version := server.SidecarMailPolicyMigrationVersion()
	if version == 0 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "custom mail policy hosts", snMainnetMigrationColumns("network_dns_custom_host",
			snMainnetMigrationColumn{name: "mail_policy_mx", kind: "text[]"},
			snMainnetMigrationColumn{name: "mail_policy_departure", kind: "timestamp without time zone"},
		)),
	}
}

// The history is bounded by the clock index and by deletion of its exact
// source check. The marker follows both table and index (QD-2243).
func mailObservationMigrationContracts() []snMainnetMigrationContract {
	version := server.SidecarMailObservationMigrationVersion()
	if version == 0 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "mail DNS observation history",
			migrationFp2Table("mail_dns_observation"),
			snMainnetMigrationColumns("mail_dns_observation",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "domain", kind: "character varying(253)", notNull: true},
				snMainnetMigrationColumn{name: "owner", kind: "character varying(256)", notNull: true},
				snMainnetMigrationColumn{name: "rrtype", kind: "character varying(16)", notNull: true},
				snMainnetMigrationColumn{name: "checked_at", kind: "timestamp without time zone", notNull: true},
				snMainnetMigrationColumn{name: "result", kind: "character varying(16)", notNull: true}),
			snMainnetMigrationConstraints("mail_dns_observation",
				"PRIMARY KEY (network_id, domain, owner, rrtype, checked_at)",
				"FOREIGN KEY (network_id, domain, owner, rrtype) REFERENCES mail_dns_check(network_id, domain, owner, rrtype) ON DELETE CASCADE",
				"CHECK (((result)::text = ANY ((ARRAY['ok'::character varying, 'propagating'::character varying, 'missing'::character varying, 'wrong'::character varying, 'unreachable'::character varying, 'bogus'::character varying, 'by_design'::character varying, 'note'::character varying, 'dmarc_weakened'::character varying])::text[])))"),
			migrationFp2Index("mail_dns_observation", "mail_dns_observation_age", "checked_at", "", false)),
	}
}
