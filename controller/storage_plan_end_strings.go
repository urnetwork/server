// SPDX-License-Identifier: MPL-2.0

package controller

// The text of the mail about a network's files after its plan's end (storage_plan_end.go). The English is
// localizations' keys email_plan_end_<key>, from which the translations are made; each comes here under its locale
// (trialMailLocales). A locale that is missing reads English. A placeholder is {name}.

var storagePlanEndStrings = map[string]map[string]string{
	"title": {
		"en": "Your files are deleted on {date}",
	},
	"title_ended": {
		"en": "Your plan ended. Your files stay until {date}",
	},
	"preheader": {
		"en": "Before then, pay again, bring your storage home or take everything out.",
	},
	"eyebrow": {
		"en": "Storage",
	},
	"ended": {
		"en": "Your plan ended on {end_date}, and no credit pays for what you store with us.",
	},
	"ended_team": {
		"en": "The plan of your Team {team} ended on {end_date}, and no credit pays for what it stores with us.",
	},
	"day": {
		"en": "Our servers still have {size} of yours: your files and mail, your agents’ sessions and notes, and your saved passwords and keys. You can open all of it and take it out, but nothing new is saved there. On {date} at 00:00 UTC we delete it. After that, nobody can bring it back.",
	},
	"ways": {
		"en": "To keep it, do one of these before then:",
	},
	"way_pay": {
		"en": "Pay again. With a plan or credit, everything stays as it is.",
	},
	"way_home": {
		"en": "Bring your storage home. In any URnetwork app, open Account, then Storage, and choose one of your own devices. It keeps your files from then on.",
	},
	"way_out": {
		"en": "Take everything out. In any URnetwork app, open Account, then Storage, and save a copy that ordinary programs open.",
	},
	"stays": {
		"en": "Your account, your devices and your settings stay as they are, and so do the settings of your mail and your agents.",
	},
	"button": {
		"en": "Choose a plan",
	},
	"why": {
		"en": "Sent to you because you own this network or manage its billing.",
	},
}
