package model

import (
	_ "embed"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/session"
)

// The email domains no verification or password reset code is sent to, and
// that no email sign-up with a password uses (owner, 2026-12-08: "Block farm
// + disposable domains"). A sign-up farm made thousands of sign-ups an hour at
// throwaway domains; the codes to them soft-bounced, put the SES account on
// probation, and the probation case asked for disposable domains to be
// blocked. A person with an address at a blocked domain signs up with Google,
// Apple or a seed phrase instead. An account that already verified such an
// address still signs in with its password, but is sent no code there.
//
// A list names an address when it lists the address's domain or its
// registrable domain (the public suffix list), so every subdomain of a listed
// domain is named with it. An address is blocked when:
//   - an explicit list names it: email_domain_block/farm_email_domains.conf,
//     the farm's own domains, or the vault's email_domain_block.yml,
//     `blocked_domains`, read on every call, so a domain is added without a
//     deploy and takes effect at once; or
//   - email_domain_block/disposable_email_blocklist.conf names it and
//     email_domain_block/privacy_forwarding_domains.conf does not. The first
//     is the disposable email domain list of
//     https://github.com/disposable-email-domains/disposable-email-domains
//     (CC0 1.0), verbatim at commit dca9932d56b7a38a6337efe296c8838bf0562a87
//     (2026-12-07); to update it, replace the file with a newer commit's and
//     name the commit here. The second keeps privacy forwarding and alias
//     services, whose addresses reach a real inbox, out of it whatever a
//     newer list says (owner, 2026-12-08: our users are privacy-minded).
//
// The vault list fails closed: an entry that is not a lowercase-able DNS name
// of two or more labels, or that is a public suffix (such as "com" or
// "co.uk", which would block everyone under it), rejects the whole vault list,
// which then blocks nothing; the committed lists still apply. A missing vault
// resource is an empty list.

// The vault resource of the domains blocked without a deploy.
const emailDomainBlockVaultResourceName = "email_domain_block.yml"

//go:embed email_domain_block/disposable_email_blocklist.conf
var disposableEmailBlocklistConf string

//go:embed email_domain_block/farm_email_domains.conf
var farmEmailDomainsConf string

//go:embed email_domain_block/privacy_forwarding_domains.conf
var privacyForwardingDomainsConf string

// The refusal code of an email sign-up with a password at a blocked domain,
// which clients localize, falling back to the message. A code refused is
// AuthVerifySendErrorCodeEmailDomainBlocked.
const NetworkCreateErrorCodeEmailDomainBlocked = "email_domain_blocked"

// The normalized entry, or ok false for one that is not a DNS name of two or
// more labels or that is a public suffix.
func normalizeEmailDomainBlockEntry(value string) (string, bool) {
	domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
	if domain == "" || 253 < len(domain) || strings.ContainsAny(domain, "@*[]:/ \t") {
		return "", false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return "", false
	}
	for _, label := range labels {
		if label == "" || 63 < len(label) || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for _, char := range label {
			if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-') {
				return "", false
			}
		}
	}
	if suffix, _ := publicsuffix.PublicSuffix(domain); suffix == domain {
		return "", false
	}
	return domain, true
}

// The entries as a set, or ok false when any entry is malformed.
func parseEmailDomainBlockEntries(entries []string) (domains map[string]bool, ok bool) {
	domains = map[string]bool{}
	for _, entry := range entries {
		domain, valid := normalizeEmailDomainBlockEntry(entry)
		if !valid {
			return map[string]bool{}, false
		}
		domains[domain] = true
	}
	return domains, true
}

// The entries of a committed list: one domain a line; blank lines and lines
// starting with # are skipped.
func emailDomainBlockConfEntries(conf string) []string {
	entries := []string{}
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		entries = append(entries, line)
	}
	return entries
}

// The lists an address is checked against, as sets of normalized domains.
type emailDomainBlockLists struct {
	// the maintained disposable list
	disposable map[string]bool
	// the privacy forwarding domains the disposable list never blocks
	allowed map[string]bool
	// the farm's domains and the vault's: blocked whatever the allowed list says
	explicit map[string]bool
}

// Whether an address whose domain and registrable domain are `names` is
// blocked: an explicit list names it, or the disposable list does and the
// allowed list does not.
func (self *emailDomainBlockLists) blocked(names []string) bool {
	for _, name := range names {
		if self.explicit[name] {
			return true
		}
	}
	for _, name := range names {
		if self.allowed[name] {
			return false
		}
	}
	for _, name := range names {
		if self.disposable[name] {
			return true
		}
	}
	return false
}

// The entries of a committed list as a set. Their entries are tested to be
// well formed (TestCommittedEmailDomainBlockListsAreWellFormed); a malformed
// one here is skipped alone, as the lists cannot be corrected without a deploy.
func committedEmailDomainBlockSet(conf string) map[string]bool {
	domains := map[string]bool{}
	for _, entry := range emailDomainBlockConfEntries(conf) {
		if domain, ok := normalizeEmailDomainBlockEntry(entry); ok {
			domains[domain] = true
		}
	}
	return domains
}

// The committed lists, parsed once.
var committedEmailDomainBlock = sync.OnceValue(func() *emailDomainBlockLists {
	return &emailDomainBlockLists{
		disposable: committedEmailDomainBlockSet(disposableEmailBlocklistConf),
		allowed:    committedEmailDomainBlockSet(privacyForwardingDomainsConf),
		explicit:   committedEmailDomainBlockSet(farmEmailDomainsConf),
	}
})

// The minimum time between two reports of an unreadable vault list.
const emailDomainBlockReportInterval = time.Minute

var emailDomainBlockLastReport atomic.Int64

// Reports an unreadable vault list at most once per interval: it is read on
// every call.
func reportEmailDomainBlockVault(err error) {
	now := time.Now().UnixNano()
	last := emailDomainBlockLastReport.Load()
	if now-last < int64(emailDomainBlockReportInterval) || !emailDomainBlockLastReport.CompareAndSwap(last, now) {
		return
	}
	glog.Warningf("[auth]the vault's %s blocks no domain: %s\n", emailDomainBlockVaultResourceName, err)
}

// The vault's blocked domains, read now. A missing resource is no domain; an
// unreadable or malformed one blocks no domain and is reported.
func vaultEmailDomainBlock() map[string]bool {
	resource, err := server.Vault.SimpleResource(emailDomainBlockVaultResourceName)
	if err != nil {
		// not configured
		return map[string]bool{}
	}
	config := &struct {
		BlockedDomains []string `yaml:"blocked_domains"`
	}{}
	if err := resource.UnmarshalYamlE(config); err != nil {
		reportEmailDomainBlockVault(err)
		return map[string]bool{}
	}
	domains, ok := parseEmailDomainBlockEntries(config.BlockedDomains)
	if !ok {
		reportEmailDomainBlockVault(errors.New("a blocked_domains entry is not a registrable domain"))
		return map[string]bool{}
	}
	return domains
}

// Whether the normalized email address is at a blocked domain: its domain or
// its registrable domain is listed. Anything that is not an email address is
// not blocked.
func EmailDomainBlocked(normalUserAuth string) bool {
	at := strings.LastIndexByte(normalUserAuth, '@')
	if at <= 0 || at == len(normalUserAuth)-1 {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(normalUserAuth[at+1:]), ".")
	if host == "" {
		return false
	}
	// an address under a network's own name: who loses the name would lose the
	// account with it (DESIGN-NAMES.md S9)
	if root := strings.TrimSuffix(DnsUserRoot(), "."); root != "" && (host == root || strings.HasSuffix(host, "."+root)) {
		return true
	}
	names := []string{host}
	if registrable, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil && registrable != host {
		names = append(names, registrable)
	}
	committed := committedEmailDomainBlock()
	if committed.blocked(names) {
		return true
	}
	// the vault's domains are explicit
	vault := &emailDomainBlockLists{explicit: vaultEmailDomainBlock()}
	return vault.blocked(names)
}

// What a refusal is for.
const (
	emailDomainBlockedSignUp = "sign_up"
	emailDomainBlockedCode   = "code"
)

// The refusal messages, in the languages ur.io ships, English first.
var emailDomainBlockedMessages = map[string]map[string]string{
	emailDomainBlockedSignUp: {
		"en": "We can't create accounts with email addresses at this domain. Please use another email address, or sign up with Google, Apple or a seed phrase.",
		"es": "No podemos crear cuentas con direcciones de correo de este dominio. Usa otra dirección de correo o regístrate con Google, Apple o una frase semilla.",
		"de": "Mit E-Mail-Adressen dieser Domain können wir keine Konten erstellen. Bitte verwende eine andere E-Mail-Adresse oder registriere dich mit Google, Apple oder einer Seed-Phrase.",
		"zh": "无法使用该域名的邮箱地址创建账户。请使用其他邮箱地址，或通过 Google、Apple 或助记词注册。",
		"ru": "Мы не можем создавать аккаунты с адресами электронной почты этого домена. Используйте другой адрес или зарегистрируйтесь через Google, Apple или с помощью сид-фразы.",
		"ar": "لا يمكننا إنشاء حسابات بعناوين بريد إلكتروني من هذا النطاق. يُرجى استخدام عنوان بريد إلكتروني آخر، أو التسجيل باستخدام Google أو Apple أو عبارة الاسترداد.",
	},
	emailDomainBlockedCode: {
		"en": "We can't send codes to email addresses at this domain. Please use another email address, or sign in with Google, Apple or a seed phrase.",
		"es": "No podemos enviar códigos a direcciones de correo de este dominio. Usa otra dirección de correo o inicia sesión con Google, Apple o una frase semilla.",
		"de": "An E-Mail-Adressen dieser Domain können wir keine Codes senden. Bitte verwende eine andere E-Mail-Adresse oder melde dich mit Google, Apple oder einer Seed-Phrase an.",
		"zh": "无法向该域名的邮箱地址发送验证码。请使用其他邮箱地址，或通过 Google、Apple 或助记词登录。",
		"ru": "Мы не можем отправлять коды на адреса электронной почты этого домена. Используйте другой адрес или войдите через Google, Apple или с помощью сид-фразы.",
		"ar": "لا يمكننا إرسال رموز إلى عناوين البريد الإلكتروني في هذا النطاق. يُرجى استخدام عنوان بريد إلكتروني آخر، أو تسجيل الدخول باستخدام Google أو Apple أو عبارة الاسترداد.",
	},
}

// The most languages a request's Accept-Language is read for.
const emailDomainBlockedMaxLanguages = 8

// The refusal message for `purpose` in the first of `languages` (BCP 47 tags,
// most preferred first) it has, English for none.
func emailDomainBlockedMessage(purpose string, languages []string) string {
	messages := emailDomainBlockedMessages[purpose]
	for _, language := range languages {
		base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(language)), "-")
		base, _, _ = strings.Cut(base, "_")
		if message, ok := messages[base]; ok {
			return message
		}
	}
	return messages["en"]
}

// The languages of a request: the client's own, then its Accept-Language.
func emailDomainBlockedLanguages(clientSession *session.ClientSession, locales []string) []string {
	languages := append([]string{}, locales...)
	if clientSession != nil {
		languages = append(languages, onboarding.AcceptLanguages(clientSession.Header["Accept-Language"], emailDomainBlockedMaxLanguages)...)
	}
	return languages
}

// The refusal of a verification or password reset code to an address at a
// blocked domain: a 400 whose message the client shows, with the code
// AuthVerifySendErrorCodeEmailDomainBlocked for clients that localize.
type EmailDomainBlockedError struct {
	Message string
}

func (self *EmailDomainBlockedError) Error() string {
	return "400 " + self.Message
}

// The refusal of a code to userAuth, a normalized email or phone, or nil when
// its domain is not blocked.
func emailDomainBlockedCodeRefusal(clientSession *session.ClientSession, userAuth string) error {
	if !EmailDomainBlocked(userAuth) {
		return nil
	}
	return &EmailDomainBlockedError{
		Message: emailDomainBlockedMessage(emailDomainBlockedCode, emailDomainBlockedLanguages(clientSession, nil)),
	}
}

// The code refusal message for a request's languages (English for a nil
// session), for a caller outside this package that refuses a code itself (an
// email change).
func EmailDomainBlockedCodeMessage(clientSession *session.ClientSession) string {
	return emailDomainBlockedMessage(emailDomainBlockedCode, emailDomainBlockedLanguages(clientSession, nil))
}
