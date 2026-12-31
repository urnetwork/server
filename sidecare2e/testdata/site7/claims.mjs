// What a claim ledger lets ur.io/cli say, by the site's own words (src/config/cli-page.js) and claims (cli-claims.js):
//
//   node claims.mjs <STAGE/site/claims> < a claim ledger
//
// prints one line of json: words, each piece of text that the page may show with the ledger as it is; on, by switch, all
// that it may show with that switch on; and unheld, the claims that it still makes once the ledger has no record of them.
import { readFileSync } from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

const config = path.join(path.resolve(process.argv[2]), "src/config");
const { cliPage } = await import(pathToFileURL(path.join(config, "cli-page.js")));
const models = JSON.parse(readFileSync(path.join(config, "cli-models.json"), "utf8"));
const ledger = JSON.parse(readFileSync(0, "utf8"));

// a part's own name, and that of the claim it rests on, are no words of the page
const texts = (value) => typeof value === "string" ? [value.replaceAll("`", "").replace(/\s+/g, " ").trim()] :
  value && typeof value === "object" ? Object.entries(value).flatMap(([key, one]) => ["id", "claim"].includes(key) ? [] : texts(one)) : [];
const said = (changed) => texts(cliPage({ ledger: { ...ledger, ...changed }, models }));
const refused = (id) => {
  try {
    said({ page: ledger.page.filter((record) => record.id !== id) });
    return false;
  } catch {
    return true;
  }
};
const switches = [...new Set(ledger.page.flatMap((record) => record.switch ?? []))];
console.log(JSON.stringify({
  words: said({}),
  on: Object.fromEntries(switches.map((name) => [name, said({ switches: { ...ledger.switches, [name]: true } }).join("\n")])),
  unheld: ledger.page.map(({ id }) => id).filter((id) => !refused(id)),
}));
