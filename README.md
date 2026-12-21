# 🎵 MusicBot — Telegram voice chat music bot em Go

Bot de grupo do Telegram que toca música no **voice chat** usando:

- **[gotgbot](https://github.com/PaulSonOfLars/gotgbot)** — comandos e botões (Bot API);
- **[gotd](https://github.com/gotd/td)** — conexão MTProto de uma **conta de usuário assistente** que entra na chamada;
- **[FallenAPI](https://t.me/FallenApiBot)** — provedor **principal** (opcional, com chave; API do @FallenApiBot, hoje em `api.onegrab.fun`): busca por texto no YouTube (escolhendo o resultado que bate com título/cantor, não o primeiro), resolve links Spotify/Apple Music/SoundCloud/JioSaavn/Deezer/Tidal/etc. e baixa as faixas, inclusive do YouTube;
- **[TypeTube-Go](https://github.com/playeon/TypeTube-Go)** — complemento/reserva: fallback de busca/resolve/download quando a Fallen falha (quota/429, 5xx, timeout, sem resultado compatível) ou não está configurada;
- **ffmpeg/libopus** — conversão local para Opus 48 kHz estéreo, frames de 20 ms.

## Como funciona o áudio (sem “falhar” no meio)

```text
/play blinding lights
  → Fallen busca o texto no YouTube e resolve links Spotify/Apple/SoundCloud/etc.; link do YouTube resolve na TypeTube
  → download tenta a Fallen primeiro; se ela falhar (quota/429/5xx/timeout), cai pra TypeTube
  → baixa o arquivo de áudio COMPLETO p/ cache local (nunca stream direto da URL)
  → ffprobe valida codec/duração
  → ffmpeg local produz frames Opus (stream-copy do melhor Opus disponível
    se já for 48k estéreo; senão transcodifica p/ Opus 192k c10) com buffer
    de leitura (~5s)
  → player envia 1 pacote RTP a cada 20ms, seq/timestamp contínuos na sessão
  → gotd transmite no voice chat
```

O **join na call começa já no `/play`, em paralelo** com a busca e o download (o aquecimento do ICE fica escondido atrás deles), e a **próxima faixa da fila é baixada em segundo plano enquanto a atual toca** (prefetch de uma faixa só), então troca/skip não espera download. Quando a fila esvazia, a conta fica mais `IDLE_LEAVE_SECONDS` (padrão **60s**) na call e depois sai, voltando livre pro pool; um `/play` antes do prazo cancela a saída sem pagar o join de novo. Pausa, seek e troca de faixa emitem frames de silêncio para não congelar o relógio RTP; pular uma faixa pausada já começa a próxima tocando.

```text
┌─ Grupo (supergrupo + voice chat ativo)
│   Usuário: /play <nome ou URL>
│   Bot (gotgbot): player rich (capa, título, barra, fila retrátil)
│        [II/▷] [⥁] [‣‣I] [▢]
│   Assistente (gotd, conta de usuário): entra na chamada e transmite
└─ FallenAPI (principal: busca/resolve/download) + TypeTube-Go (reserva): resolve + baixa arquivo → cache local
```

## Comandos

| Comando | Quem pode | O que faz |
|---|---|---|
| `/play <nome ou URL>` (alias `/p`) | Membros | Aceita busca, links do YouTube (`watch`, `youtu.be`, `shorts`, `music.youtube.com`), links Spotify/Apple Music/SoundCloud/etc. (via FallenAPI) e playlists/álbuns (expande até 25 faixas). Status Buscando/Preparando durante a preparação; o painel com thumb nasce já tocando e apaga o comando/status. Pedido com algo já tocando vira um aviso “foi adicionada à fila” (sem player novo) |
| `/start` / `/help` | Todos | Ajuda |
| `/queue` / `/fila` | Membros | Abre a fila do player (força o bloco retrátil abrir) |
| `/now` / `/agora` | Membros | Reabre/atualiza o painel da faixa atual |
| `/skip` | Membros | Pula a faixa atual (fila vazia: avisa e a atual continua tocando; com loop, reinicia a atual) |
| `/pause` / `/resume` | Membros | Pausa/continua (retoma fila parada) |
| `/stop` | Membros | Para e limpa a fila; o assistente sai da chamada |
| `/seek <segundos>` | Membros | Ex.: `/seek -30`, `/seek 45` |
| `/richplayer` | Membros | Reenvia/atualiza o player principal em Rich Message (`sendRichMessage`), que é **criado sozinho** ao tocar (tempo real: capa, título, barra `▰▱` do player original, fila retrátil e os 4 controles); o painel clássico é só fallback se a criação do rich falhar |
| `/clean` | Dono (`OWNER_ID`) | Limpa o cache de áudios baixados, preservando tocando/próxima; responde arquivos/MB liberados. Para qualquer outra pessoa (ou sem `OWNER_ID`) é silêncio total |
| `/admin` | Dono (`OWNER_ID`) | No privado, manda botão Mini App pro painel admin (`APP_URL/admin`): contas assistentes (adicionar número→código→2FA, trocar, remover), cache e calls ativas. Silêncio total para qualquer outra pessoa |

Os botões do player (só ícones, callbacks `controls …`) são uma fileira única — `[II/▷] [⥁] [‣‣I] [▢]` — e qualquer membro do grupo pode usá-los: play e pause são **um só slot** que alterna (`II` vermelho tocando, `▷` verde pausado), loop e pular azuis, parar sempre vermelho (seek ±30s agora é só pelo comando `/seek`). No rich player a fila fica **dentro da mensagem do player**, num bloco **nativo recolhível** do Telegram (`📃 Fila: N faixas`, começa retraída; sem botão duplicado — o estado aberto/fechado fica no servidor para persistir entre as edições de progresso (`/queue` força abrir; tocar no resumo expande na hora, como espiada)), e na visão `/queue` cada música tem botões de tocar agora e excluir. O aviso “foi adicionada à fila” tem um botão 🗑 para apagar a própria mensagem. O parar apaga o player sem enviar outro. Pedir música com outra tocando não cria player novo: só edita o contador do painel e deixa um aviso “foi adicionada à fila”. Quando uma **nova música começa a tocar**, o player é **reenviado como mensagem nova** no fim do chat (a anterior é apagada); pause/resume/seek/fila editam a mesma mensagem, e o loop reiniciando a mesma faixa não reenvia.

## Pré-requisitos

1. **Bot do Telegram** — fale com [@BotFather](https://t.me/BotFather), `/newbot`, guarde o token.
   - Adicione o bot ao supergrupo. **Promova-o a admin com a permissão de convidar usuários pelo link**: é assim que ele traz a conta assistente automaticamente pra grupos onde ela ainda não está (link de uso único, válido por 10 min). Sem essa permissão ele avisa no grupo e alguém precisa adicionar a assistente manualmente. Admin também permite apagar a mensagem de comando/status (o controle da reprodução é de qualquer membro).
   - Opcional no BotFather: `/setprivacy` → *Disable* (não é obrigatório para comandos/botões).
2. **API key da FallenAPI** (principal, opcional mas recomendada) — pelo [@FallenApiBot](https://t.me/FallenApiBot), comando `/apikey`; e **API key da TypeTube** (reserva) — grátis pelo [@TypeTubeBot](https://t.me/TypeTubeBot). Sem a chave da Fallen, o bot usa só a TypeTube.
3. **Conta assistente dedicada** (não use sua conta principal):
   - crie `api_id`/`api_hash` em [my.telegram.org](https://my.telegram.org);
   - ela entra sozinha nos grupos onde o bot é admin com permissão de convidar pelo link (grupo público: entra pelo username); sem isso, adicione-a manualmente pelo app;
   - um admin humano **inicia o voice chat** — o assistente entra nele em seguida.
4. **ffmpeg com libopus** e **ffprobe** — três opções: (a) o do sistema (`pacman -S ffmpeg` no Arch, `apt install ffmpeg` no Debian); (b) o Docker, cuja imagem já inclui o ffmpeg; (c) **embutido no projeto**: `./scripts/fetch-ffmpeg.sh` baixa um build estático oficial para `third_party/ffmpeg/` (ignorado pelo Git) e o bot passa a usá-lo automaticamente quando `FFMPEG_PATH`/`FFPROBE_PATH` não estão definidos.

## Rodando localmente

```bash
cp .env.example .env   # preencha os valores
go build -o musicbot ./cmd/bot
./musicbot -check      # valida token, Fallen configurada, quota TypeTube, ffmpeg/ffprobe
./musicbot             # primeira vez: login por telefone — digite o número da conta
                       # assistente, o código recebido e a senha 2FA (oculta)
```

Na primeira execução em modo `gotd`, o login é **por número de telefone**: o bot pede o número (use `TELEGRAM_ASSISTANT_PHONE` no `.env` para fixá-lo ou digite no terminal), envia o código e pede a **senha 2FA** (digitação oculta), com nova tentativa em caso de código/senha errados. Depois a sessão fica salva em `ASSISTANT_SESSION_FILE` — **trate esse arquivo como uma senha**: permissão restrita, fora do Git. O número precisa já estar registrado no Telegram (o bot não cria contas).

**Várias contas assistentes:** o bot mantém um pool de contas (`ACCOUNTS_DIR`, padrão `data/accounts`): cada grupo pega uma conta livre (uma call por conta, vários grupos ao mesmo tempo). A conta legada do `.env` entra no pool sem mover o arquivo. Com `APP_URL` (HTTPS público) e `OWNER_ID` definidos, o dono gerencia tudo pelo **painel admin** (`/admin` no privado → miniapp): adicionar conta (número → código → 2FA), trocar, remover, ver estado (livre/tocando/sessão revogada), cache e calls. O login do painel valida a assinatura `initData` do Telegram no servidor e só o `OWNER_ID` entra. **Backup de `data/accounts` é backup das contas** — guarde como senha.

Sem credenciais do assistente, defina `ASSISTANT_MODE=dryrun`: comandos, fila, download e player funcionam, mas nenhum áudio real sai (útil para testar).

## Rodando com Docker

```bash
cp .env.example .env   # preencha os valores
docker compose up --build
```

No primeiro login do assistente, rode uma vez de forma interativa para digitar telefone/código/2FA, ou gere a sessão localmente e copie o arquivo para o volume `music-session`. Cache de músicas, sessão legada e o pool de contas persistem nos volumes `music-cache`, `music-session` e `music-accounts` (`ACCOUNTS_DIR=/data/accounts` na imagem).

## Configuração (`.env`)

Copie o [`.env.example`](.env.example) para `.env` e preencha só as **8 essenciais** — todo o resto tem padrão no código e fica comentado no bloco avançado do próprio exemplo:

| Variável | Pra que serve |
|---|---|
| `TELEGRAM_BOT_TOKEN` | Token do bot (@BotFather) |
| `TELEGRAM_APP_ID` / `TELEGRAM_APP_HASH` | Credenciais da conta assistente (my.telegram.org) |
| `FALLEN_API_KEY` | FallenAPI/OneGrab, provedor principal (@FallenApiBot `/apikey`); vazia = desligada |
| `TYPETUBE_API_KEY` | TypeTube, reserva (@TypeTubeBot) — obrigatória pra subir |
| `OWNER_ID` | ID do dono; libera `/clean` e o painel `/admin` |
| `APP_URL` | URL pública HTTPS (webhook + painel admin); sem ela, polling e sem painel |
| `VOICE_ENGINE` | `gotd` (padrão, Go puro) ou `ntgcalls` (lib nativa, join rápido; ver abaixo) |

Avançadas (modo/porta, timeouts, transporte, diretórios, teto de cache, saída por ociosidade, ffmpeg, workers, NTgCalls) estão comentadas no `.env.example` com os padrões, e a tabela completa fica no [REFERENCE.md](REFERENCE.md#2-variáveis-de-ambiente).

## Webhook (opcional)

Com `MODE=webhook` (e `APP_URL`/`PORT` definidos), o Telegram passa a fazer POST direto no nosso servidor em vez do long polling — sem os warnings de `getUpdates` timeout e com updates/clicks chegando na hora. O secret é **gerado a cada boot** e registrado via `setWebhook` (não fica no `.env` nem no log). Como o Telegram só entrega em portas públicas 443/80/88/8443/8880, o `PORT` interno precisa estar atrás de um reverse proxy ou túnel, por exemplo:

```text
# Caddyfile
bot.exemplo.com {
    reverse_proxy 127.0.0.1:8000
}
```

Depois é só subir com `MODE=webhook APP_URL=https://bot.exemplo.com ./musicbot`. Sem `MODE` (ou `MODE=polling`), os updates vêm por polling; se `APP_URL` estiver definido, o servidor HTTP sobe mesmo assim só para o painel admin (`/admin` + `/api/admin/*`).

## Motor NTgCalls (join rápido)

Em algumas redes o join WebRTC do gotd/pion demora muito (medido: ~25s com a
música já em cache, tentativas de ICE estourando timeout). O motor
**NTgCalls** (lib nativa oficial, a mesma dos bots de música em produção)
negocia a call no lugar do pion; a conta assistente, a sessão e toda a
sinalização MTProto continuam no gotd. Pause/resume/skip/stop/seek,
join em paralelo e prefetch funcionam igual.

Pré-requisitos: Go, gcc e `unzip`/`curl`/`sha256sum`. A lib é baixada de
versão **fixada** (v4.0.0-rc02, shared, com checksum conferido) para
`third_party/ntgcalls/` — nunca vai pro Git. A v4 é RC, mas é a única
linha com controle de bitrate do encoder Opus: nas estáveis
(v2.2.5/v3.0.7) o áudio crava em 32 kbps (qualidade de voz, bem pior que
o caminho gotd), sem nenhum botão no header pra mudar. Com a v4 o bot
pede 192 kbps explicitamente, igual ao `OPUS_BITRATE` do motor gotd.

```bash
./scripts/fetch-ntgcalls.sh
VOICE_ENGINE=ntgcalls CGO_ENABLED=1 go run -tags ntgcalls ./cmd/bot
```

Sem a tag `ntgcalls` o build continua Go puro/estático, e
`VOICE_ENGINE=ntgcalls` num binário sem a tag **falha na subida** com
instruções (nunca cai pro gotd em silêncio). Pra voltar: `VOICE_ENGINE=gotd`
(ou remova a variável) e rode do jeito normal.

No Docker: `docker build --build-arg WITH_NTGCALLS=1 .` e rode com
`-e VOICE_ENGINE=ntgcalls`. O build padrão (sem o arg) não muda.

## Deploy na VPS (imagem pronta)

A cada push na `main`, o workflow `.github/workflows/container.yml`
builda a imagem `linux/amd64` já com NTgCalls e publica no GHCR como
`ghcr.io/gr1ksdev/musicbot:latest` (mais uma tag `sha-<curto>` por
commit, pra rollback trocando a tag no compose). Na VPS não se
builda nada — só baixa:

```bash
git clone https://github.com/gr1ksdev/MusicBOT && cd MusicBOT
cp .env.example .env   # preencher as essenciais
docker compose pull
docker compose up -d
```

No `.env` da VPS: `VOICE_ENGINE=ntgcalls` (a imagem já vem com a
lib), `OWNER_ID` pro `/admin`/`/clean` e `APP_URL` HTTPS se for usar
webhook/miniapp — nesse caso descomente o `ports:` no
`docker-compose.yml` e aponte o proxy reverso pra porta interna.
Cache, sessão e contas do pool ficam nos volumes nomeados e
sobrevivem a `pull`/`up` novos. O pacote GHCR nasce privado: deixe-o
público nas configurações do pacote (o repo já é público) ou faça
`docker login ghcr.io` na VPS antes do `pull`.

O log mostra a duração do join em partes (`joined voice chat (ntgcalls)`
com `join_duration`, `join_rpc_duration`, `connect_duration`) pra comparar
com o motor gotd no mesmo grupo/música em cache, e o
`ntgcalls publishing started` traz `bitrate_bps=192000`. Falha final de
join continua WARN no log + erro no painel. O log interno da lib é
filtrado por padrão (só WARN/ERROR reais; os avisos inofensivos de todo
join são suprimidos) — `NTGCALLS_DEBUG=1` libera tudo pra diagnóstico.
Os frames PCM externos são de 10 ms (o tamanho que o sink da lib
consome; 20 ms picotava o áudio) com timestamp de captura, e o
bitrate do encoder pode ser trocado sem recompilar via
`NTGCALLS_BITRATE_BPS` (padrão 192000). Ao fim de cada faixa,
`ntgcalls publishing stats` resume frames/atrasos do pacing.

Limitações: Linux amd64/arm64 (glibc); a lib é LGPL-3.0 e entra como link
dinâmico (`.so`); o teto de qualidade de "participante comum" da call
continua — o ganho é entrar rápido, não milagre de áudio.

## Limitações do MVP

- **Uma call por conta:** cada conta assistente toca num grupo por vez; com várias contas no pool, vários grupos tocam ao mesmo tempo. Sem conta livre, o grupo aguarda (erro visível no player; `/resume` retenta).
- **Voice chat:** supergrupos com voice chat já iniciado por um admin; o assistente entra nele.
- Resolução de grupos privados pelo assistente usa os diálogos recentes da conta (primeiras ~100 conversas) ou o `@username` público do grupo. Mantenha o assistente ativo no grupo.
- Fila em memória: reiniciar o bot limpa a fila (o cache de músicas permanece).
- Playlists expandem só a primeira página retornada pela API (até 25 faixas; sem paginação por cursor ainda).
- Sem botão de volume por enquanto (exige reprocessar o áudio; entra depois dos controles básicos).
- Sem `/vplay` e persistência em banco — próximos passos. Detalhes operacionais em [REFERENCE.md](REFERENCE.md).

## Estrutura

```text
cmd/bot                  wiring, -check, sinais, polling/webhook (admin.go: adaptadores do painel)
internal/config          .env/ambiente (MODE, APP_URL, PORT, modos do assistente)
internal/bot             gotgbot: comandos, botões, player rich + painel clássico (fallback), anti-flood
internal/player          fila por chat, estados, ritmo RTP, seek/pause/skip, saída por ociosidade
internal/music           provedores: FallenAPI principal (fallen.go + busca pontuada em search.go) + TypeTube reserva, cache com teto
internal/stream          ffprobe + ffmpeg → frames Opus (demuxer Ogg)
internal/assistant       gotd: login, join com retry/WriteAudio, motor NTgCalls; modo dryrun
internal/accounts        pool de contas assistentes (sessão por conta, login pelo painel)
internal/admin           miniapp admin do dono (HTML embutido + API, initData validado)
```

## Testes

```bash
go test ./...
go vet ./...
```

Os testes cobrem fila e continuidade RTP (seq/timestamp entre faixas), pausa com silêncio, skip (inclusive skip durante pause), stop, seek reiniciando o produtor no offset certo, keep-alive entre faixas, fallback RTP quando o publisher está desabilitado, pool de contas e API admin com fakes, demuxer Ogg, produção real com ffmpeg (se presente), seleção/extração de campos da TypeTube (thumb/artista/link), normalização de links do YouTube, expansão de playlist, painel (caption clicável, teclado só ícones, anti-flood com `retry after`), fluxo de login por telefone/2FA com sessão fake e parsing de `MODE`/`APP_URL`/`PORT` — tudo sem Telegram real.

## Troubleshooting

- **“no active voice chat”** — inicie o voice chat no grupo (admin) e use `/play` de novo ou `/resume`.
- **Assistente fora do grupo** — se o bot for admin com permissão de convidar usuários pelo link, ela entra sozinha no primeiro `/play`. Se não for, o bot avisa no grupo: promova-o a admin com essa permissão (ou adicione a assistente manualmente) e use `/resume`. Grupo com aprovação de novos membros: um admin precisa aprovar o pedido dela.
- **Botão não responde para um membro** — confira se o clique foi no painel atual (um painel antigo é ignorado; use `/now`) e se o bot não está sem permissão de apagar mensagens, o que só afeta a limpeza de comando/status.
- **Join falhando na 1ª tentativa** — normal em algumas redes (ICE/STUN): o bot repete até 4 vezes com timeout curto e, uma vez conectado, fica na call até a fila esvaziar + `IDLE_LEAVE_SECONDS`. Se persistir, teste outra rede/VPS ou o motor NTgCalls (`VOICE_ENGINE=ntgcalls`).
- **Painel com `Too Many Requests`** — o anti-flood respeita o `retry after` do Telegram e atualiza em seguida; cliques em excesso nos botões também podem esbarrar no limite da API.
- **ffmpeg sem libopus** — erro ao iniciar; instale um ffmpeg completo ou use o Docker.
- **Quota/429 da FallenAPI** — busca/resolve/download caem automaticamente pra TypeTube (reserva); veja seu plano no `@FallenApiBot` (`/mykey`). Play de texto gasta 2 requisições da quota diária (busca + download). O arquivo dela costuma vir como mensagem num canal do Telegram (`cdnurl` `t.me/...`) e quem baixa é a conta assistente — ela precisa ter acesso a esse canal, senão o download também cai pra reserva.
- **Quota/429 da TypeTube** — veja o plano em `@TypeTubeBot`; o bot mostra o erro no painel.
- **Login do assistente travado esperando código/senha** — rode o bot num terminal interativo (não como serviço destacado) na primeira vez; depois que a sessão for salva, pode rodar em background/Docker.
- **Código de login não chega** — confira o número (formato `+55...`), olhe as outras sessões do Telegram (o código costuma ir para lá primeiro) e digite `resend` no prompt após o timeout.
