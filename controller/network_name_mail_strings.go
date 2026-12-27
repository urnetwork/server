// SPDX-License-Identifier: MPL-2.0

package controller

// The words of the mails about a network's name (network_name_notice.go), by locale. A key without a locale reads
// English. A placeholder is {name}. URnetwork, X, Account, Profile and Name are what the app shows in that language: the
// last three as its tabs and rows are called there (localizations account, profile, name_label).
//
// The mails are calm and exact: what happened, what stays, what the person can do and until when. Nobody is accused, and
// the other side is never described.

import (
	"fmt"
	"strings"
)

var networkNameMailStrings = map[string]map[string]string{
	"eyebrow": {"en": "Network name"},
	"why.network": {
		"en": "You get this mail because you decide about your network's name.",
	},
	"why.claimant": {"en": "You get this mail because you claimed a network name at URnetwork."},
	"why.reporter": {"en": "You get this mail because you reported a network name at URnetwork."},
	"button.case":  {"en": "Open the case"},
	"people": {
		"en": "A person reviews every name claim and report every day and is copied on every message, and an AI agent helps sort them and follows a written process.",
	},
	"reason": {"en": "The reason: {text}"},
	"appeal": {"en": "If you think this is wrong, you can appeal in the case until {date}. Another person decides then."},
	"where":  {"en": "You find it in the app under Account, Profile, Name."},

	"claimed.title": {"en": "Someone claimed your network name {name}"},
	"claimed.what": {
		"en": "Somebody signed in with the X account of this name and claimed {name}. On {date} the name moves to their network, unless you object before then.",
	},
	"claimed.stays": {
		"en": "Only the name moves. Your network stays yours, with your devices, your plan, your files and the address that never changes.",
	},
	"claimed.pick": {
		"en": "Pick another name in the app under Account, Profile, Name. If you pick none, your network will be called {next}.",
	},
	"claimed.object": {
		"en": "If the name should stay with you, object in the same place. A person at URnetwork then decides, and nothing moves before that.",
	},
	"claimed.mail": {
		"en": "If you have a public address under this name, mail to it keeps reaching you for 90 days after the name moves. It never reaches the other network.",
	},

	"claimed_person.what": {
		"en": "Somebody signed in with the X account of this name and claimed {name}. A person at URnetwork decides about it. The name stays yours until then.",
	},
	"claimed_person.answer": {"en": "Say why it should stay with you until {date}."},

	"remind.title": {"en": "Your network name {name} moves on {date}"},
	"remind.what":  {"en": "Someone claimed {name} with the X account of this name. On {date} it moves to their network, unless you object before then."},

	"claim_ended.title": {"en": "You keep the network name {name}"},
	"claim_ended.what":  {"en": "The claim on {name} has ended. The name stays yours, and you don't need to do anything."},

	"moved_from.title": {"en": "Your network is now called {next}"},
	"moved_from.what":  {"en": "The name {name} went to another network. Your network and everything in it stays yours."},
	"moved_from.free":  {"en": "If you want another name, you can take one now in the app under Account, Profile, Name."},
	"moved_from.mail": {
		"en": "Mail to your address under {name} keeps reaching you until {date}, and never reaches the other network. Change that address wherever you use it.",
	},
	"moved_from.appeal": {"en": "If you think this is wrong, you can appeal in the case. A person at URnetwork decides then."},

	"moved_address.title": {"en": "Your address {host} ends"},
	"moved_address.what": {
		"en": "The name {name}, which your network had before, went to another network. Your address {host} keeps working until {date}, and mail to it never reaches the other network.",
	},

	"case_notice.title": {"en": "Someone claims a right to the name {name}"},
	"case_notice.registered": {
		"en": "Somebody asks for your network name {name}, because of the registered mark {mark} ({office}, {number}).",
	},
	"case_notice.unregistered": {"en": "Somebody asks for your network name {name}, because of the mark {mark}, which isn't registered."},
	"case_notice.likeness":     {"en": "Somebody asks for your network name {name}, because it is their own name."},
	"case_notice.checked": {
		"en": "Their claim is complete, and it was checked that this right exists and that they can speak for it. Nothing is decided. A person at URnetwork decides once you had time to answer.",
	},
	"case_notice.answer": {"en": "Answer in the case until {date}. You can ask there for 7 more days. Without your answer, the decision rests on what is known."},

	"rename.title": {"en": "Your network needs another name"},
	"rename.what":  {"en": "A person at URnetwork decided that your network can't keep the name {name}."},
	"rename.pick": {
		"en": "Pick another name until {date} in the app under Account, Profile, Name. After that, your network gets one. Everything else in it stays as it is.",
	},

	"renamed.what": {"en": "The name {name} is gone, as a person at URnetwork had decided. You can take another one in the app under Account, Profile, Name."},

	"hidden.title": {"en": "Your network name {name} isn't shown in public lists"},
	"hidden.what": {
		"en": "People reported the name, so others don't see it in lists while it is looked at. Your network works as before. A person at URnetwork looks at it within 24 hours.",
	},

	"moved_to.title": {"en": "Your network is now called {name}"},
	"moved_to.what":  {"en": "The name {name} is yours. You can publish its address in the app under Account, Profile, Name."},
	"moved_to.later": {"en": "The address {host} is the earlier network's until {date}. You can publish it after that."},

	"lapsed.title":     {"en": "Your claim on {name} has ended"},
	"lapsed.x_renamed": {"en": "Your X account no longer has the handle that goes with this name."},
	"lapsed.x_gone":    {"en": "Your X account doesn't exist any more, or X suspended it."},
	"lapsed.x_unread":  {"en": "Your X account couldn't be read at X for 3 days."},
	"lapsed.standing":  {"en": "Your network is restricted now, so it can't take a name."},
	"lapsed.other":     {"en": "It can't go on as things are now."},
	"lapsed.again":     {"en": "The name stays where it was. If this changes, you can claim it again."},

	"case_opened.title": {"en": "Your claim on the name {name} is here"},
	"case_opened.what":  {"en": "It is checked at its source within one working day. If something is missing, you get a mail."},
	"case_opened.token": {"en": "To show that you speak for this name, put this on your official website or profile, and leave it there until the decision: {text}"},
	"case_opened.keep":  {"en": "Keep this mail. Its link opens your case without an account, so don't pass it on."},

	"case_person.title": {"en": "A person decides about {name}"},
	"case_person.what":  {"en": "Your claim on {name} goes to a person at URnetwork, who decides until {date}. The name stays where it is until then."},

	"ask.title": {"en": "Your claim on {name} needs something more"},
	"ask.until": {"en": "Answer in the case until {date}. After that, the claim closes."},

	"incomplete.title": {"en": "Your claim on {name} is closed"},
	"incomplete.what":  {"en": "What was asked for didn't come in time. The network that has the name wasn't told of your claim."},

	"take.title": {"en": "The name {name} waits for you"},
	"take.what": {
		"en": "Make a network at URnetwork, or sign in to yours, and take the name in the case until {date}. After that, anybody can have it.",
	},

	"case_again.title": {"en": "You already claimed the name {name}"},
	"case_again.what":  {"en": "Your claim on this name is still open, so what was just sent wasn't added. Add to it in the case. If you sent nothing, there's nothing to do."},

	"acted.title":    {"en": "Something was done in your case about {name}"},
	"acted.answer":   {"en": "An answer was sent with the link from our mail."},
	"acted.appeal":   {"en": "The decision was appealed with the link from our mail. A case can be appealed once."},
	"acted.withdraw": {"en": "The claim was taken back with the link from our mail, and the case is closed."},
	"acted.take":     {"en": "A network at URnetwork took the name with the link from our mail."},
	"acted.not_you":  {"en": "If this wasn't you, write to support@ur.io at once."},

	"message.title": {"en": "A message about the name {name}"},

	"upheld.title.holder":   {"en": "The name {name} goes to whoever claimed it"},
	"upheld.what.holder":    {"en": "A person at URnetwork decided this. The name moves on {date}. Pick another one in the app under Account, Profile, Name before then, or your network gets one."},
	"upheld.title.claimant": {"en": "Your claim on {name} was accepted"},
	"upheld.what.claimant":  {"en": "A person at URnetwork decided this. You get the name on {date}, unless the network that has it appeals."},

	"refused.title.claimant": {"en": "Your claim on {name} wasn't accepted"},
	"refused.what.claimant":  {"en": "A person at URnetwork decided that the name stays where it is."},
	"refused.title.holder":   {"en": "Your appeal about {name} wasn't accepted"},
	"refused.what.holder":    {"en": "Another person at URnetwork looked at it, and the decision stands. This ends the case."},

	"appealed.title": {"en": "The decision about {name} was appealed"},
	"appealed.what":  {"en": "Another person at URnetwork decides now. Nothing moves until then. You get a mail with the decision."},

	"reversed.title.holder":   {"en": "Your appeal about {name} was accepted"},
	"reversed.what.holder":    {"en": "The earlier decision doesn't count any more. The name stays with you, or comes back to you within the hour."},
	"reversed.title.claimant": {"en": "The decision about {name} was changed"},
	"reversed.what.claimant":  {"en": "Another person at URnetwork looked at it after an appeal. The name stays with the network that had it, or goes back to it within the hour."},

	"kept.title.holder":   {"en": "You keep the network name {name}"},
	"kept.what.holder":    {"en": "A person at URnetwork decided that the name stays with you."},
	"kept.title.claimant": {"en": "The decision about {name} stands"},
	"kept.what.claimant":  {"en": "It was appealed, and another person at URnetwork came to the same decision. This ends the case."},

	"report.title":     {"en": "What was decided about {name}"},
	"report.dismissed": {"en": "A person at URnetwork looked at your report and decided that the network can keep the name."},
	"report.rename":    {"en": "A person at URnetwork looked at your report and decided that the network needs another name."},
	"report.deleted":   {"en": "Your address was used for this mail alone and is deleted now."},
}

// The key's words in the locale, with {name} placeholders filled from args (name, value pairs). A key that isn't there
// panics: the tests render every notice.
func networkNameMailText(locale string, key string, args ...string) string {
	translations, ok := networkNameMailStrings[key]
	if !ok {
		panic(fmt.Errorf("network name mail string %q does not exist", key))
	}
	locale = trialMailLocale(locale)
	text, ok := translations[locale]
	if alias := trialMailLocaleAliases[locale]; !ok && alias != "" {
		text, ok = translations[alias]
	}
	if !ok {
		text = translations["en"]
	}
	pairs := []string{}
	for i := 0; i+1 < len(args); i += 2 {
		pairs = append(pairs, "{"+args[i]+"}", args[i+1])
	}
	return strings.NewReplacer(pairs...).Replace(text)
}
