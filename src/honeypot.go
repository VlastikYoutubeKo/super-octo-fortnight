package main

// A believable Czech "home television over the network" magazine that exists
// only to waste the time of scanners and crawlers. Every page is generated
// from its own URL (the URL seeds the random generator), so nothing is stored,
// a page always looks the same, and every page links to dozens of pages that
// do not exist until somebody asks for them: related articles, previous/next,
// category and tag pages with endless pagination, a month archive, search, RSS.
// The text is generic reading material: no shop, no login, no prices, no
// reviews of real products and no real brand.

import (
	"fmt"
	"hash/fnv"
	"html"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const hpSiteName = "Domácí televize po síti"

var hpSections = []struct{ Path, Name, Blurb string }{
	{"navody", "Návody", "Postupy pro zprovoznění televize přes domácí síť."},
	{"reseni-problemu", "Řešení problémů", "Co zkontrolovat, když se obraz seká, zamrzá nebo zmizí."},
	{"technologie", "Technologie", "Jak jednotlivé části televize po síti fungují."},
	{"slovnik", "Slovník", "Krátké vysvětlení pojmů, na které narazíte."},
	{"poznamky", "Poznámky", "Zápisky z praxe a drobné postřehy."},
}

var hpTopics = []string{
	"M3U playlist", "EPG průvodce programem", "Xtream Codes API", "TVHeadend", "Kodi", "VLC přehrávač",
	"FFmpeg", "HLS a MPEG-TS", "přenosová rychlost", "latence streamu", "Wi-Fi připojení", "ethernetový kabel",
	"router a QoS", "DNS nastavení", "VPN tunel", "nahrávání pořadů", "timeshift", "kodek H.264", "kodek HEVC",
	"zvukové stopy", "titulky", "Android TV box", "Apple TV", "Raspberry Pi", "domácí NAS", "Docker kontejner",
	"Plex a Jellyfin", "záloha konfigurace", "XMLTV soubor", "ikonky kanálů", "řazení kanálů", "rodičovský zámek",
	"multicast", "IGMP snooping", "firewall a porty", "aktualizace firmwaru", "synchronizace zvuku", "deinterlacing",
	"rozlišení a poměr stran", "HDR a barevný prostor",
}

var hpTitleTpls = []string{
	"%s: co byste měli vědět", "%s krok za krokem", "%s: nejčastější chyby a jak se jim vyhnout", "Praktický průvodce: %s",
	"%s v domácí síti", "%s: poznámky z praxe", "%s – otázky a odpovědi", "%s: rychlá kontrola", "Slovníček: %s",
	"%s bez zbytečné teorie", "%s: základy pro začátečníky", "%s: na co si dát pozor",
}

var hpHeadings = []string{
	"Základní princip", "Co se obvykle pokazí", "Rychlá kontrola", "Nastavení v praxi", "Na co si dát pozor",
	"Kdy to nemá smysl řešit", "Postup měření", "Drobnosti, které se přehlížejí", "Shrnutí", "Jak postupovat dál",
}

var hpOpen = []string{
	"Téma „%s“ řeší dřív nebo později každý, kdo si doma poskládá vlastní televizní systém.",
	"U „%s“ se většina potíží ukáže až ve chvíli, kdy se na stream dívá víc lidí najednou.",
	"Než se pustíte do nastavování, vyplatí se pochopit, jakou roli hraje „%s“.",
	"Podle zkušeností z domácích instalací stojí za řadou problémů právě „%s“.",
	"Tento text vysvětluje „%s“ bez zbytečné teorie a bez předpokladů o vašem vybavení.",
	"Když se řekne „%s“, mnoho lidí si představí složité nastavování, ve skutečnosti jde většinou o pár hodnot.",
}

var hpMid = []string{
	"Nejdřív si poznamenejte, co přesně se děje: kdy se problém objevil, na kterém kanálu a na jakém zařízení.",
	"Změňte vždy jen jednu věc najednou, jinak se nedozvíte, co ve skutečnosti pomohlo.",
	"Pokud se „%s“ chová jinak na kabelu a jinak po Wi-Fi, hledejte chybu v bezdrátovém spojení.",
	"Zapisujte si výsledky měření, i když vypadají nudně; za měsíc se vám budou hodit.",
	"Většina přehrávačů umí zobrazit statistiky přehrávání, kde je vidět zahazování snímků a velikost vyrovnávací paměti.",
	"Příliš malá vyrovnávací paměť dělá z každého výpadku viditelné zaseknutí, příliš velká zase prodlužuje přepínání kanálů.",
	"U „%s“ platí, že méně často znamená více: zbytečné zásahy do nastavení obvykle situaci zhorší.",
	"Když si nejste jistí, vraťte se k výchozímu nastavení a změny dělejte postupně.",
	"Domácí síť bývá nejslabší tam, kde se to nečeká, například u starého switche nebo prodlužovacího kabelu.",
	"Zkuste stejný zdroj otevřít na jiném zařízení; tím rychle poznáte, jestli je chyba v zařízení, nebo v síti.",
	"Pozor na to, že časté přepínání kanálů zvyšuje zátěž serveru i vašeho routeru.",
	"Pokud používáte nahrávání, počítejte s tím, že záznam i sledování využívají stejnou přenosovou kapacitu.",
	"Pro „%s“ si vytvořte krátký kontrolní seznam a procházejte ho vždy ve stejném pořadí.",
	"Zálohujte konfiguraci před každou větší změnou; vrátit se zpět je pak otázka minuty.",
	"Dokumentace k programům bývá stručná, takže se vyplatí číst i diskuze uživatelů, kde se řeší reálné případy.",
	"Nepodceňujte aktualizace: opravy chyb často vyřeší potíže, které se na první pohled tváří jako problém sítě.",
	"Zvuk a obraz se mohou rozjet i bez problémů se sítí, často stačí jiný režim přehrávání nebo jiný výstup zvuku.",
	"Čas od času stojí za to projít si, které služby v síti běží, a vypnout ty, které nepotřebujete.",
	"Při testování používejte kanál, který dobře znáte, abyste si všimli i sebemenší odchylky.",
	"Nastavení časového pásma a hodin hraje větší roli, než by se zdálo, hlavně u programového průvodce.",
	"Rozlišení samo o sobě kvalitu neurčuje; důležitější je stabilní přenosová rychlost bez kolísání.",
}

var hpClose = []string{
	"Nic z toho není složité, jen to chce trpělivost a zápisník.",
	"Pokud problém přetrvává, je pravděpodobně mimo vaši domácí síť.",
	"K tématu se vraťte, až budete mít základní hodnoty zaznamenané, a porovnávejte.",
	"Drobné, nenápadné změny obvykle porazí ty velké a efektní.",
	"Takto se většina potíží dá zúžit během pár minut.",
}

var hpChecklist = []string{
	"Zkontrolujte, že „%s“ používá aktuální verzi.",
	"Ověřte, že zařízení i router mají správný čas a časové pásmo.",
	"Zapište si výchozí hodnoty ještě před první změnou.",
	"Vyzkoušejte stejný zdroj na dvou různých zařízeních.",
	"Odpojte nepoužívané síťové prvky a změřte rychlost znovu.",
	"Projděte záznamy (logy) a hledejte opakující se chybu.",
	"Zálohujte konfiguraci a zkontrolujte, že se záloha dá obnovit.",
	"Porovnejte chování na kabelu a po Wi-Fi.",
}

var hpFAQ = [][2]string{
	{"Musím „%s“ nastavovat ručně?", "Ve většině případů stačí výchozí hodnoty. Ruční zásah se vyplatí, až když máte změřený konkrétní problém."},
	{"Jak poznám, že je „%s“ v pořádku?", "Obraz i zvuk jsou plynulé, přepínání kanálů trvá rozumnou dobu a v záznamech se neopakují stejné chyby."},
	{"Je lepší kabel, nebo Wi-Fi?", "Kabel je stabilnější. Wi-Fi je pohodlná, ale citlivější na rušení a vzdálenost od routeru."},
	{"Mám zálohovat nastavení „%s“?", "Ano. Záloha je nejlevnější pojistka proti vlastní chybě."},
	{"Za jak dlouho se projeví změna?", "Často okamžitě, u programového průvodce ale až po příštím načtení dat."},
	{"Stačí restart zařízení?", "Restart pomůže jen dočasně, pokud příčinu nenajdete. Zapisujte si, kdy se potíž vrací."},
}

var hpAuthors = []string{"Redakce", "Marek S.", "Petra K.", "Tomáš V.", "Jana R.", "Ondřej H."}

var hpCzFold = strings.NewReplacer(
	"á", "a", "č", "c", "ď", "d", "é", "e", "ě", "e", "í", "i", "ň", "n", "ó", "o", "ř", "r", "š", "s", "ť", "t",
	"ú", "u", "ů", "u", "ý", "y", "ž", "z", "Á", "a", "Č", "c", "Ď", "d", "É", "e", "Ě", "e", "Í", "i", "Ň", "n",
	"Ó", "o", "Ř", "r", "Š", "s", "Ť", "t", "Ú", "u", "Ů", "u", "Ý", "y", "Ž", "z",
)

var (
	hpIDRe    = regexp.MustCompile(`^[0-9a-z]{6}$`)
	hpTagRe   = regexp.MustCompile(`^[a-z0-9-]{3,40}$`)
	hpRouteRe = regexp.MustCompile(`^/(navody|reseni-problemu|technologie|slovnik|poznamky)(?:/(?:strana/([0-9]{1,5})|([a-z0-9-]{8,120})))?/?$`)
	hpArchRe  = regexp.MustCompile(`^/archiv/(20[12][0-9])/(0[1-9]|1[0-2])(?:/strana/([0-9]{1,5}))?/?$`)
	hpTagPg   = regexp.MustCompile(`^/stitek/([a-z0-9-]{3,40})(?:/strana/([0-9]{1,5}))?/?$`)
)

type hpRand struct {
	r    *rand.Rand
	used map[string]bool
}

func newHPRand(key string) hpRand {
	h := fnv.New64a()
	h.Write([]byte(key))
	return hpRand{r: rand.New(rand.NewSource(int64(h.Sum64()))), used: map[string]bool{}}
}
func (g hpRand) pick(a []string) string { return a[g.r.Intn(len(a))] }
func (g hpRand) n(n int) int            { return g.r.Intn(n) }

// pickU picks a sentence not used yet on this page (when the bank allows it).
func (g hpRand) pickU(a []string) string {
	for i := 0; i < 12; i++ {
		s := a[g.r.Intn(len(a))]
		if !g.used[s] {
			g.used[s] = true
			return s
		}
	}
	return a[g.r.Intn(len(a))]
}

func hpSlugify(s string) string {
	s = strings.ToLower(hpCzFold.Replace(s))
	var b strings.Builder
	dash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func (g hpRand) newID() string {
	const al = "0123456789abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 6)
	for i := range b {
		b[i] = al[g.n(36)]
	}
	return string(b)
}

type hpArt struct {
	Section, ID, Slug, Title, Topic, Author string
	Date                                    time.Time
}

func hpMake(section, id string) hpArt {
	g := newHPRand("art:" + section + ":" + id)
	topic := g.pick(hpTopics)
	title := fmt.Sprintf(g.pick(hpTitleTpls), topic)
	slug := hpSlugify(title)
	if len(slug) > 70 {
		slug = strings.Trim(slug[:70], "-")
	}
	d := time.Date(2019+g.n(8), time.Month(1+g.n(12)), 1+g.n(28), 0, 0, 0, 0, time.UTC)
	return hpArt{Section: section, ID: id, Slug: slug + "-" + id, Title: title, Topic: topic, Author: g.pick(hpAuthors), Date: d}
}

func (a hpArt) URL() string { return "/" + a.Section + "/" + a.Slug }

func hpCzDate(d time.Time) string {
	m := []string{"ledna", "února", "března", "dubna", "května", "června", "července", "srpna", "září", "října", "listopadu", "prosince"}
	return fmt.Sprintf("%d. %s %d", d.Day(), m[d.Month()-1], d.Year())
}

func hpTpl(g hpRand, tpl, topic string) string {
	if strings.Contains(tpl, "%s") {
		return fmt.Sprintf(tpl, topic)
	}
	return tpl
}

func hpParagraph(g hpRand, topic string, open bool) string {
	var s []string
	if open {
		s = append(s, hpTpl(g, g.pick(hpOpen), topic))
	}
	for i, k := 0, 2+g.n(3); i < k; i++ {
		s = append(s, hpTpl(g, g.pickU(hpMid), topic))
	}
	s = append(s, g.pickU(hpClose))
	return strings.Join(s, " ")
}

func hpSomeArticles(g hpRand, n int, section string) []hpArt {
	out := make([]hpArt, 0, n)
	for i := 0; i < n; i++ {
		sec := section
		if sec == "" {
			sec = hpSections[g.n(len(hpSections))].Path
		}
		out = append(out, hpMake(sec, g.newID()))
	}
	return out
}

func hpLinkList(arts []hpArt) string {
	var b strings.Builder
	b.WriteString("<ul>")
	for _, a := range arts {
		fmt.Fprintf(&b, `<li><a href="%s">%s</a></li>`, a.URL(), html.EscapeString(a.Title))
	}
	b.WriteString("</ul>")
	return b.String()
}

func hpSidebar(seed string) string {
	g := newHPRand("side:" + seed)
	var b strings.Builder
	b.WriteString(`<aside><h3>Nejčtenější</h3>` + hpLinkList(hpSomeArticles(g, 6, "")))
	b.WriteString(`<h3>Štítky</h3><p class="tags">`)
	for i := 0; i < 10; i++ {
		t := hpTopics[g.n(len(hpTopics))]
		fmt.Fprintf(&b, `<a href="/stitek/%s">%s</a> `, hpSlugify(t), html.EscapeString(t))
	}
	b.WriteString(`</p><h3>Archiv</h3><p class="tags">`)
	for i := 0; i < 8; i++ {
		y, m := 2019+g.n(8), 1+g.n(12)
		fmt.Fprintf(&b, `<a href="/archiv/%d/%02d">%02d/%d</a> `, y, m, m, y)
	}
	b.WriteString(`</p></aside>`)
	return b.String()
}

func hpPage(title, desc, body, seed string) string {
	var nav strings.Builder
	for _, s := range hpSections {
		fmt.Fprintf(&nav, `<a href="/%s/">%s</a>`, s.Path, s.Name)
	}
	return `<!DOCTYPE html><html lang="cs"><head><meta charset="UTF-8"><meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<meta name="robots" content="noindex, nofollow"><meta name="description" content="` + html.EscapeString(desc) + `">` +
		`<link rel="alternate" type="application/rss+xml" title="` + hpSiteName + `" href="/rss.xml"><title>` + html.EscapeString(title) + ` | ` + hpSiteName + `</title><style>` +
		`:root{color-scheme:light dark}*{box-sizing:border-box}body{margin:0;font:17px/1.7 Georgia,'Times New Roman',serif;background:#f6f5f2;color:#25272a}` +
		`.wrap{max-width:62rem;margin:0 auto;padding:0 20px}header{border-bottom:1px solid #d8d6d0;padding:18px 0 10px}` +
		`header strong{font-size:1.25rem}nav{margin-top:6px;display:flex;flex-wrap:wrap;gap:4px 18px;font:15px system-ui,sans-serif}` +
		`form.s{margin-top:8px}form.s input{font:15px system-ui,sans-serif;padding:5px 8px;border:1px solid #bbb;border-radius:4px}` +
		`.cols{display:grid;grid-template-columns:minmax(0,1fr) 15rem;gap:32px}@media(max-width:760px){.cols{display:block}}` +
		`a{color:#1f4f9c}h1{font-size:1.75rem;line-height:1.25;margin:1.1em 0 .3em}h2{font-size:1.2rem;margin-top:1.7em}h3{font:600 .95rem system-ui,sans-serif;margin:1.4em 0 .3em}` +
		`p{margin:0 0 1em}ul{padding-left:1.2em}li{margin:.3em 0}.meta{font:14px system-ui,sans-serif;color:#80848a;margin-bottom:1.2em}` +
		`.toc{background:#ecebe6;padding:10px 16px;border-radius:6px;font:15px system-ui,sans-serif}.toc ol{margin:.3em 0;padding-left:1.2em}` +
		`table{border-collapse:collapse;width:100%;font:15px system-ui,sans-serif;margin:1em 0}td,th{border:1px solid #d3d1ca;padding:6px 10px;text-align:left}` +
		`aside{font:15px system-ui,sans-serif}aside ul{padding-left:1.1em}.tags a{display:inline-block;margin:0 8px 4px 0}` +
		`.card{padding:12px 0;border-bottom:1px solid #dedcd5}.card h2{margin:0 0 .15em;font-size:1.1rem}.pager{display:flex;justify-content:space-between;font:15px system-ui,sans-serif;margin:1.5em 0}` +
		`footer{padding:24px 0 40px;color:#80848a;font:14px system-ui,sans-serif;border-top:1px solid #d8d6d0;margin-top:2em}` +
		`@media(prefers-color-scheme:dark){body{background:#17181a;color:#e3e4e6}header,footer,.card{border-color:#303236}a{color:#8db0ff}.toc{background:#202225}td,th{border-color:#34373b}}` +
		`</style></head><body><div class="wrap"><header><strong><a href="/" style="color:inherit;text-decoration:none">` + hpSiteName + `</a></strong><nav>` + nav.String() +
		`<a href="/rss.xml">RSS</a></nav><form class="s" action="/hledat" method="get"><input name="q" maxlength="60" placeholder="Hledat v článcích" aria-label="Hledat"></form></header>` +
		`<div class="cols"><main>` + body + `</main>` + hpSidebar(seed) + `</div>` +
		`<footer>` + hpSiteName + ` · poznámky o sledování televize přes domácí síť, psané pomalu a bez reklam.</footer></div></body></html>`
}

func hpCard(a hpArt) string {
	g := newHPRand("card:" + a.Section + ":" + a.ID)
	ex := hpTpl(g, g.pick(hpOpen), a.Topic)
	return fmt.Sprintf(`<div class="card"><h2><a href="%s">%s</a></h2><div class="meta">%s · %s</div><p>%s</p></div>`,
		a.URL(), html.EscapeString(a.Title), hpCzDate(a.Date), hpSectionName(a.Section), html.EscapeString(ex))
}

func hpSectionName(p string) string {
	for _, s := range hpSections {
		if s.Path == p {
			return s.Name
		}
	}
	return p
}

func hpHome() string {
	g := newHPRand("home")
	var b strings.Builder
	b.WriteString(`<h1>Televize po síti, bez mýtů a bez reklam</h1>`)
	b.WriteString(`<p>Sbírka krátkých textů o tom, jak dostat televizní vysílání do vlastní domácí sítě a udržet ho v chodu: od základních pojmů přes nastavení až po hledání chyb.</p>`)
	for _, a := range hpSomeArticles(g, 8, "") {
		b.WriteString(hpCard(a))
	}
	b.WriteString(`<div class="pager"><span></span><a href="/navody/strana/2">Starší články</a></div>`)
	return hpPage("Televize po síti", "Poznámky o sledování televize přes domácí síť.", b.String(), "home")
}

func hpPager(base string, page int) string {
	var b strings.Builder
	b.WriteString(`<div class="pager">`)
	if page > 1 {
		prev := fmt.Sprintf("%s/strana/%d", base, page-1)
		if page == 2 {
			prev = base + "/"
		}
		fmt.Fprintf(&b, `<a href="%s">Novější</a>`, prev)
	} else {
		b.WriteString(`<span></span>`)
	}
	fmt.Fprintf(&b, `<a href="%s/strana/%d">Starší</a></div>`, base, page+1)
	return b.String()
}

func hpSectionIndex(section string, page int) string {
	sec := hpSections[0]
	for _, s := range hpSections {
		if s.Path == section {
			sec = s
		}
	}
	g := newHPRand(fmt.Sprintf("idx:%s:%d", section, page))
	var b strings.Builder
	fmt.Fprintf(&b, `<h1>%s</h1><p>%s</p>`, sec.Name, html.EscapeString(sec.Blurb))
	for _, a := range hpSomeArticles(g, 10, section) {
		b.WriteString(hpCard(a))
	}
	b.WriteString(hpPager("/"+section, page))
	title := sec.Name
	if page > 1 {
		title += ", strana " + strconv.Itoa(page)
	}
	return hpPage(title, sec.Blurb, b.String(), fmt.Sprintf("%s:%d", section, page))
}

func hpListing(kind, key, heading string, page int, base string) string {
	g := newHPRand(fmt.Sprintf("%s:%s:%d", kind, key, page))
	var b strings.Builder
	fmt.Fprintf(&b, `<h1>%s</h1>`, html.EscapeString(heading))
	for _, a := range hpSomeArticles(g, 10, "") {
		b.WriteString(hpCard(a))
	}
	b.WriteString(hpPager(base, page))
	return hpPage(heading, heading, b.String(), kind+key)
}

func hpArticle(section, id string) string {
	a := hpMake(section, id)
	g := newHPRand("body:" + section + ":" + id)
	var b strings.Builder
	fmt.Fprintf(&b, `<nav class="meta"><a href="/">Úvod</a> › <a href="/%s/">%s</a></nav>`, section, hpSectionName(section))
	fmt.Fprintf(&b, `<h1>%s</h1><div class="meta">%s · %s · %d min čtení</div>`, html.EscapeString(a.Title), html.EscapeString(a.Author), hpCzDate(a.Date), 3+g.n(8))

	nsec := 4 + g.n(3)
	heads := make([]string, nsec)
	perm := g.r.Perm(len(hpHeadings))
	for i := range heads {
		heads[i] = hpHeadings[perm[i]]
	}
	b.WriteString(`<div class="toc"><strong>Obsah</strong><ol>`)
	for i, h := range heads {
		fmt.Fprintf(&b, `<li><a href="#s%d">%s</a></li>`, i+1, h)
	}
	b.WriteString(`</ol></div>`)
	fmt.Fprintf(&b, `<p style="margin-top:1em">%s</p>`, html.EscapeString(hpParagraph(g, a.Topic, true)))

	for i, h := range heads {
		fmt.Fprintf(&b, `<h2 id="s%d">%s</h2>`, i+1, h)
		fmt.Fprintf(&b, `<p>%s</p>`, html.EscapeString(hpParagraph(g, a.Topic, false)))
		switch i {
		case 1:
			b.WriteString(`<ul>`)
			for _, k := range g.r.Perm(len(hpChecklist))[:4] {
				fmt.Fprintf(&b, `<li>%s</li>`, html.EscapeString(hpTpl(g, hpChecklist[k], a.Topic)))
			}
			b.WriteString(`</ul>`)
		case 2:
			vals := []string{"nízká", "střední", "vysoká"}
			b.WriteString(`<table><tr><th>Připojení</th><th>Stabilita</th><th>Dosah</th><th>Citlivost na rušení</th></tr>`)
			for _, row := range []string{"Ethernetový kabel", "Wi-Fi 5 GHz", "Wi-Fi 2,4 GHz", "Powerline adaptér"} {
				fmt.Fprintf(&b, `<tr><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>`, row, vals[g.n(3)], vals[g.n(3)], vals[g.n(3)])
			}
			b.WriteString(`</table><p class="meta">Orientační porovnání, skutečné hodnoty se liší podle prostředí.</p>`)
		}
	}

	b.WriteString(`<h2>Časté otázky</h2>`)
	for _, k := range g.r.Perm(len(hpFAQ))[:3] {
		fmt.Fprintf(&b, `<h3>%s</h3><p>%s</p>`, html.EscapeString(hpTpl(g, hpFAQ[k][0], a.Topic)), html.EscapeString(hpFAQ[k][1]))
	}

	prev, next := hpMake(section, g.newID()), hpMake(section, g.newID())
	fmt.Fprintf(&b, `<div class="pager"><a href="%s">« %s</a><a href="%s">%s »</a></div>`, prev.URL(), html.EscapeString(prev.Title), next.URL(), html.EscapeString(next.Title))

	b.WriteString(`<h3>Související články</h3>` + hpLinkList(hpSomeArticles(g, 8, "")))
	b.WriteString(`<h3>Štítky</h3><p class="tags">`)
	for i := 0; i < 5; i++ {
		t := hpTopics[g.n(len(hpTopics))]
		fmt.Fprintf(&b, `<a href="/stitek/%s">%s</a> `, hpSlugify(t), html.EscapeString(t))
	}
	b.WriteString(`</p>`)
	return hpPage(a.Title, hpTpl(g, g.pick(hpOpen), a.Topic), b.String(), section+":"+id)
}

func hpSearch(q string) string {
	q = strings.TrimSpace(q)
	if len(q) > 60 {
		q = q[:60]
	}
	g := newHPRand("search:" + strings.ToLower(q))
	var b strings.Builder
	if q == "" {
		fmt.Fprintf(&b, `<h1>Hledání</h1><p>Zadejte hledaný pojem.</p>`)
	} else {
		fmt.Fprintf(&b, `<h1>Výsledky hledání: „%s“</h1>`, html.EscapeString(q))
		for _, a := range hpSomeArticles(g, 10, "") {
			b.WriteString(hpCard(a))
		}
	}
	return hpPage("Hledání", "Výsledky hledání", b.String(), "search:"+q)
}

func hpRSS() string {
	g := newHPRand("rss")
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>` + hpSiteName + `</title><link>/</link><description>Televize po síti</description>`)
	for _, a := range hpSomeArticles(g, 20, "") {
		fmt.Fprintf(&b, `<item><title>%s</title><link>%s</link><guid>%s</guid><pubDate>%s</pubDate></item>`,
			html.EscapeString(a.Title), a.URL(), a.URL(), a.Date.Format(time.RFC1123Z))
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

// honeypotPage returns the body and content type for a honeypot URL, or false
// if the path does not belong to the honeypot.
func honeypotPage(path, query string) (string, string, bool) {
	const htmlCT = "text/html; charset=utf-8"
	switch path {
	case "/":
		return hpHome(), htmlCT, true
	case "/rss.xml":
		return hpRSS(), "application/rss+xml; charset=utf-8", true
	case "/hledat":
		vals, _ := url.ParseQuery(query)
		return hpSearch(vals.Get("q")), htmlCT, true
	}
	if m := hpRouteRe.FindStringSubmatch(path); m != nil {
		switch {
		case m[2] != "":
			n, _ := strconv.Atoi(m[2])
			if n < 2 {
				return "", "", false
			}
			return hpSectionIndex(m[1], n), htmlCT, true
		case m[3] != "":
			i := strings.LastIndex(m[3], "-")
			if i < 0 || !hpIDRe.MatchString(m[3][i+1:]) {
				return "", "", false
			}
			id := m[3][i+1:]
			if hpMake(m[1], id).Slug != m[3] {
				return "", "", false
			}
			return hpArticle(m[1], id), htmlCT, true
		}
		return hpSectionIndex(m[1], 1), htmlCT, true
	}
	if m := hpArchRe.FindStringSubmatch(path); m != nil {
		page := 1
		if m[3] != "" {
			page, _ = strconv.Atoi(m[3])
			if page < 2 {
				return "", "", false
			}
		}
		mo, _ := strconv.Atoi(m[2])
		return hpListing("arch", m[1]+m[2], fmt.Sprintf("Archiv: %02d/%s", mo, m[1]), page, "/archiv/"+m[1]+"/"+m[2]), htmlCT, true
	}
	if m := hpTagPg.FindStringSubmatch(path); m != nil {
		topic := ""
		for _, t := range hpTopics {
			if hpSlugify(t) == m[1] {
				topic = t
			}
		}
		if topic == "" {
			return "", "", false
		}
		page := 1
		if m[2] != "" {
			page, _ = strconv.Atoi(m[2])
			if page < 2 {
				return "", "", false
			}
		}
		return hpListing("tag", m[1], "Štítek: "+topic, page, "/stitek/"+m[1]), htmlCT, true
	}
	return "", "", false
}

func isHoneypotPath(path string) bool {
	if path == "/robots.txt" {
		return true
	}
	_, _, ok := honeypotPage(path, "")
	return ok
}

var (
	hpHits   = map[string]int{}
	hpHitsMu sync.Mutex
)

// noteHoneypotVisit logs the first request from a client and then every 50th,
// so a crawler working through the maze shows up without flooding the log.
func noteHoneypotVisit(r *http.Request) {
	ip := r.RemoteAddr
	if i := strings.LastIndex(ip, ":"); i > 0 {
		ip = ip[:i]
	}
	hpHitsMu.Lock()
	if len(hpHits) > 5000 {
		hpHits = map[string]int{}
	}
	hpHits[ip]++
	n := hpHits[ip]
	hpHitsMu.Unlock()
	if n == 1 || n%50 == 0 {
		log.Printf("Honeypot: %s has requested %d page(s), latest %s (%q)", ip, n, r.URL.Path, r.UserAgent())
	}
}

func serveHoneypot(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == "/robots.txt" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, "User-agent: *\nDisallow: /navody/\nDisallow: /reseni-problemu/\nDisallow: /technologie/\nDisallow: /slovnik/\nDisallow: /poznamky/\nDisallow: /archiv/\nDisallow: /stitek/\nDisallow: /hledat\n")
		return true
	}
	body, ct, ok := honeypotPage(r.URL.Path, r.URL.RawQuery)
	if !ok {
		return false
	}
	noteHoneypotVisit(r)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	fmt.Fprint(w, body)
	return true
}
