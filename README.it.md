<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/bunshin-logo-dark.svg">
    <img src="assets/bunshin-logo.svg" alt="bunshin" width="460">
  </picture>
</p>

<p align="center">
  <b>Desktop Linux per agenti AI, sul computer che hai già.</b><br>
  Un desktop nuovo in un decimo di secondo. Strumenti via MCP. Una console per guardare e intervenire.
</p>

<p align="center">
  <a href="README.md">English</a> ·
  <a href="#primi-passi">Primi passi</a> ·
  <a href="#come-funziona">Come funziona</a> ·
  <a href="#numeri">Numeri</a>
</p>

<p align="center">
  <img src="docs/media/console.gif" alt="La console di bunshin: tre desktop che navigano mentre gli agenti li usano" width="860">
</p>

bunshin fa girare tanti desktop Linux isolati su un computer normale, dà a qualsiasi
agente gli strumenti per usarli e ti lascia guardarli tutti dal vivo. Ogni desktop è una
macchina virtuale con un browser a 1280x800. È solo infrastruttura: l'agente lo porti tu.

C semplice dove conta, nessuna dipendenza, l'hardware che hai già. Il motore, l'agente
dentro le macchine e tutto ciò che sta intorno sono scritti per questo progetto, dalla
prima riga.

## Perché è veloce

Un desktop non viene mai avviato. Un modello si avvia una volta sola, con le finestre
aperte, e ogni desktop ne è una **copia viva**: il motore fa un fork della macchina in
esecuzione. La copia condivide memoria e disco con il modello e paga solo ciò che cambia.

<p align="center">
  <img src="docs/media/terminal.gif" alt="Tre desktop creati in circa un decimo di secondo l'uno, uno fermato su disco e fatto ripartire" width="760">
</p>

**Stato: agli inizi.** Versione 0.1, sviluppata e provata su un solo computer (Intel
x86-64, WSL2, kernel 6.18). Lì funziona dall'inizio alla fine, con una prova automatica che
lo dimostra, ma non ha ancora incontrato altre macchine. Vedi [cosa manca](#cosa-manca).

## Cosa offre

| | |
|---|---|
| **Desktop in un attimo** | circa 0,1 s per crearne uno con Firefox aperto; uno in pausa si risveglia subito |
| **Quindici strumenti MCP** | creare, fotografare lo schermo, cliccare, scrivere, premere tasti, scorrere, trascinare, eseguire comandi |
| **Una console dal vivo** | tutti i desktop in una pagina; bordo ambra mentre un agente agisce; prendi il controllo con mouse e tastiera tuoi |
| **Un clic per aprire un agente** | Claude Code, Codex, pi, Hermes e altri partono in un terminale con gli strumenti già pronti |
| **Fermare e conservare** | un desktop salvato su file torna in 0,4 s con ogni finestra dov'era, anche dopo un riavvio |
| **Memoria restituita** | ciò che un desktop libera torna subito al computer; i desktop inattivi vanno in pausa |
| **Rete per nome** | scegli tu i siti raggiungibili; il tuo computer e la rete locale restano chiusi |
| **Immagini senza amministratore** | l'immagine del desktop si costruisce da dentro una macchina: niente Docker, niente permessi speciali |
| **Nessuna dipendenza** | il motore è circa 2.000 righe di C; il resto è Go con la sola libreria standard |

## Cosa serve

- Linux su x86-64 con KVM: computer fisico, macchina cloud con virtualizzazione annidata,
  oppure WSL2 su Windows 11. Il tuo utente deve poter aprire `/dev/kvm`
  (`sudo usermod -aG kvm $USER`, poi una nuova sessione).
- `gcc`, `make`, Go 1.24 o più recente, e `mke2fs` (pacchetto `e2fsprogs`).
- Un kernel per le macchine. Su WSL2 viene trovato e usato da solo quello di WSL. Altrove
  vedi [docs/kernel.md](docs/kernel.md).

## Primi passi

```sh
git clone https://github.com/JustVugg/bunshin
cd bunshin
make                       # build/bunshin-vmm (il motore) e build/bunshin
make install               # li copia in ~/.local/bin

bunshin doctor          # controlla KVM, kernel, motore e immagine
bunshin init            # costruisce l'immagine del desktop una volta, poi accende il modello
bunshin create a b      # due desktop accesi
bunshin key a ctrl+l && bunshin type a "example.com" && bunshin key a Return
bunshin screenshot a    # scrive a.png
bunshin console         # guardali dal vivo nel browser
bunshin rm a b
```

Per compilare non si scarica nulla. La prima volta `init` costruisce l'immagine del desktop:
scarica il sistema Debian di base e i pacchetti (Xvfb, openbox, tint2, Firefox ESR), qualche
centinaio di MB, in circa dieci minuti.

Senza compilare: ogni [release](https://github.com/JustVugg/bunshin/releases) ha un
archivio con i due programmi, collegati staticamente per Linux x86-64. Scompattalo, copia
`bunshin` e `bunshin-vmm` nella stessa cartella del tuo `PATH` e parti da `bunshin doctor`.

<p align="center">
  <img src="docs/media/desktop.gif" alt="Un desktop guidato da comandi: un indirizzo scritto, una pagina caricata e fatta scorrere" width="640">
</p>

## Darlo al tuo agente

**Dalla console.** In fondo alla console c'è una barra con il logo di ogni agente
installato: Claude Code, Codex, pi, Hermes, OpenClaw, OpenCode, Gemini CLI. Un clic apre un
terminale con quell'agente già in funzione e già dotato degli strumenti di bunshin.
Sotto WSL il terminale è una scheda di Windows Terminal.

**Da terminale.**

```sh
bunshin connect                 # gli agenti trovati qui e il loro stato
bunshin connect codex pi skill  # collega questi
bunshin disconnect codex
```

`connect` scrive la voce giusta nel file di configurazione di ciascun agente, dopo averne
tenuta una copia. Conosce Claude Code, Codex (CLI, app ed estensione usano lo stesso file),
pi, OpenCode, Claude Desktop, Cursor, Gemini CLI e Windsurf. Sotto WSL trova anche Claude
Desktop e le app Codex e Cursor installate su Windows.

**A mano**, per qualsiasi client MCP:

```json
{ "mcpServers": { "bunshin": { "command": "/percorso/assoluto/bunshin", "args": ["mcp"] } } }
```

`bunshin mcp` offre quindici strumenti: `create_desktop`, `list_desktops`,
`delete_desktop`, `start_desktop`, `pause_desktop`, `fleet_status`, `screenshot`, `click`,
`move_mouse`, `drag`, `scroll`, `type_text`, `press_key`, `cursor_position` e
`run_command`. Le azioni restituiscono una schermata del risultato, e un'azione su un
desktop in pausa o fermo lo risveglia.

La guida che insegna a un agente a usare bene la flotta è in
[`skills/bunshin-desktops`](skills/bunshin-desktops/SKILL.md) (`bunshin skill` la
stampa). Per i client remoti c'è HTTP con un gettone:

```sh
BUNSHIN_MCP_TOKEN=cambiami bunshin mcp --http 127.0.0.1:7400
```

## Guardare e prendere il controllo: la console

`bunshin console` stampa il collegamento a una pagina locale con ogni desktop dal vivo,
CPU, memoria e ultima azione dell'agente. Il bordo diventa ambra mentre un agente agisce.
Clicca un desktop per seguirlo da vicino, o premi **Take control** per usare mouse e
tastiera tuoi: finché hai il controllo gli agenti possono guardare ma non toccare. È il
modo previsto per accessi, captcha e pagamenti. La pagina risponde solo su 127.0.0.1 e il
collegamento contiene un gettone.

## Come funziona

Il motore, `bunshin-vmm`, è un piccolo monitor di macchine virtuali su KVM: circa 2.000
righe di C, un processo per macchina. Quattro scelte fanno quasi tutto il lavoro.

- **Una copia è un fork().** La memoria della macchina è una mappatura privata del processo
  del motore. Per copiare una macchina accesa il motore ferma le CPU virtuali per due o tre
  millisecondi, legge il loro stato da KVM e fa fork: il processo figlio è la nuova
  macchina. Le pagine restano condivise finché una delle due non le scrive. Ogni macchina è
  sempre copiabile, e la copia di una copia è solo un altro fork.
- **Il disco è memoria condivisa.** L'immagine è mostrata alla macchina come memoria
  persistente e montata con DAX: i programmi si leggono direttamente dalla cache del
  computer, una volta per tutta la flotta. Quello che un desktop scrive resta nelle sue
  pagine private. Niente file di differenze, niente catene da compattare.
- **Nessuna scheda di rete.** I programmi escono da un proxy; ogni richiesta dice dove va,
  quindi decidi tu per nome quali siti sono raggiungibili. Il tuo computer e la rete locale
  sono chiusi ai desktop, salvo che tu li apra.
- **L'agente parla X11.** Il primo processo di ogni macchina è un agente statico
  incorporato nel motore. Fa schermate e manda mouse e tastiera parlando direttamente con
  il server X: niente da installare nell'immagine, niente programmi da avviare a ogni clic.

Approfondimenti in [docs/design.md](docs/design.md) (in inglese).

## Numeri

Misurati su un portatile (Intel i7-1355U, 25 GB, WSL2, kernel 6.18).

**Desktop con Firefox** (immagine predefinita; modello con 2 GB e 2 CPU):

| | Misurato |
|---|---|
| Creare un desktop, visto da chi lo chiede | 60–110 ms; fino a 330 ms l'uno creandone più di seguito |
| Memoria sua, appena creato | 16–38 MB |
| Memoria sua, dopo un minuto fermo | 110–150 MB (Firefox lavora in sottofondo) |
| La sua parte della memoria comune alla flotta | circa 220 MB |
| Mettere in pausa, risvegliare ed eseguire un comando | 137 ms |
| Fermare un desktop su disco | 3,3 s; file di 530–620 MB |
| Farlo ripartire dal disco ed eseguire un comando | 0,4 s |
| Avviare il modello fino allo schermo fermo (una volta) | 17 s |
| Costruire l'immagine (una volta) | circa 11 minuti |

**Immagine minima delle prove** (server X e una finestra, 512 MB), che mostra quanto costa
il motore da solo: desktop creato in 32–39 ms, macchina madre ferma 2–3 ms, circa 1 MB di
memoria propria per copia, risveglio più comando in 13–16 ms, salvataggio su file in 45 ms
e ripartenza in 37 ms.

## Spazio e limiti

`bunshin status` mostra memoria libera, desktop per stato, limiti e quanti desktop ci
stanno ancora. I desktop fermi da 10 minuti vanno in pausa; l'azione successiva li
risveglia.

- **La memoria torna indietro.** Ogni macchina segnala al motore i blocchi di memoria
  liberi e il motore li restituisce subito al computer. Nella prova, un desktop che aveva
  riempito 119 MB e poi cancellato il file è tornato a 9 MB.
- **Stop conserva tutto su disco.** `bunshin stop NOME` salva il desktop in un file e lo
  spegne: niente memoria, niente CPU, e sopravvive al riavvio del computer. `start`, o la
  prima azione, lo riporta con ogni finestra dov'era. `BUNSHIN_IDLE_STOP` ferma da soli
  i desktop inattivi. Da sapere: un desktop ripartito dal disco non condivide più la
  memoria con il modello.

Le variabili (`BUNSHIN_RESERVE_MB`, `BUNSHIN_DESKTOP_MB`, `BUNSHIN_MAX_DESKTOPS`,
`BUNSHIN_IDLE_PAUSE`, `BUNSHIN_IDLE_STOP`, `BUNSHIN_ALLOW`, `BUNSHIN_DENY`,
`BUNSHIN_PRIVATE`, `BUNSHIN_OFFLINE`) sono spiegate nel
[README inglese](README.md#room-and-limits).

## Sicurezza

Un desktop è una macchina virtuale vera: ciò che ci gira dentro resta dentro.

- **Il motore si confina da solo** prima di avviare la macchina: un filtro sulle chiamate
  di sistema gli impedisce di avviare programmi o aprire connessioni di rete, e Landlock
  gli lascia aprire solo la cartella delle macchine, l'immagine del disco e `/dev/kvm`.
- **La rete** esce solo dal filtro: indirizzi locali e privati rifiutati, tunnel solo
  sulle porte 80 e 443 salvo `BUNSHIN_PORTS`.
- **Il modello è intoccabile:** né agenti né persone possono agirci sopra, perché ciò che
  vi accade finirebbe in ogni desktop copiato.
- **Ogni copia ha casualità propria** prima di eseguire la prima istruzione: il kernel
  della copia viene avvisato e rigenera subito il suo generatore.
- **Il registro attività** non salva mai il testo digitato.
- `make fuzz` bersaglia il codice dei dispositivi con sei milioni di giri di dati ostili.

Il codice del motore è nuovo ed è stato letto dall'autore e da strumenti automatici, non
ancora da un revisore esterno.

## Codice scritto per Cua Cloud

`bunshin cua-server` espone i desktop con la stessa interfaccia del server di Cua
(`POST /cmd` e `/v1/vms`), stampa un gettone e le variabili da impostare.

## Cosa manca

- **Altri computer.** È stato provato su una sola macchina: CPU AMD, altri kernel e Linux
  su computer fisico non sono provati.
- **Cose non provate dal vero.** Il server Cua è stato provato con richieste HTTP dirette,
  non con i pacchetti cua-computer e cua-sandbox. Dei collegamenti agli agenti, le prove
  coprono Codex, pi e la skill; gli altri seguono il formato documentato di ciascuno.
- **macOS e arm64.** Il motore è solo KVM su x86-64.
- **Memoria di un browser al lavoro.** La memoria libera torna al computer, ma un desktop
  con Firefox fermo tiene comunque 110–150 MB suoi.
- **Condivisione dopo la ripartenza dal disco.** Un desktop ripartito dal suo file è una
  macchina a sé: non condivide più la memoria con il modello.
- **Rete non HTTP.** Escono solo i programmi che sanno usare un proxy HTTP (browser, curl,
  apt e simili).
- **Immagini già pronte da scaricare.** L'immagine si costruisce sul tuo computer la prima
  volta.

## Prove

```sh
make test                 # prove unitarie
make test-integration     # accende macchine vere: servono KVM, un kernel e Xvfb
```

## Licenza

Apache-2.0 (vedi `LICENSE`). I loghi degli agenti mostrati nella console appartengono ai
rispettivi proprietari: vedi `THIRD_PARTY_NOTICES.md`.
