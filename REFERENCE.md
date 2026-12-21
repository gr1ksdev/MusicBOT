# MusicBot — Referência operacional

Guia rápido de configuração, comandos, fluxos internos e diagnóstico. Para a visão geral e instalação, veja o [README.md](README.md).

## 1. Modos de operação

São dois eixos independentes:

| Eixo | Valores | Significado |
|---|---|---|
| `MODE` | `polling` (padrão), `webhook` | Como os updates do Telegram chegam (alias: `APP_MODE`) |
| `ASSISTANT_MODE` | `gotd` (padrão se houver credenciais), `rtmp`, `dryrun` | Como o áudio chega ao voice chat |
| `VOICE_ENGINE` | `gotd` (padrão), `ntgcalls` | Quem negocia/transmite a call no modo gotd; `ntgcalls` exige build `-tags ntgcalls` + lib nativa |

Combinações válidas:

- `MODE=polling` + `ASSISTANT_MODE=gotd` → bot local com long polling e VC interativa via WebRTC. **É o modo de desenvolvimento/teste.**
- `MODE=webhook` + `ASSISTANT_MODE=gotd` → produção com push de updates e VC interativa.
- `ASSISTANT_MODE=rtmp` → publica via chave de transmissão (vídeo+AAC); todo mundo só ouve. Exige assistente admin com permissão de gerenciar chamadas.
- `ASSISTANT_MODE=dryrun` → fila/download/painel funcionam, nenhum áudio real sai (sem credenciais do assistente).
- `ASSISTANT_MODE=gotd` + `VOICE_ENGINE=ntgcalls` → mesma VC interativa, mas quem negocia/transmite é a lib nativa NTgCalls (join rápido onde o ICE do pion demora); conta/sessão/sinalização continuam gotd. Build: `./scripts/fetch-ntgcalls.sh` (lib v4.0.0-rc02 fixada, checksum; v4 é a única linha com bitrate do encoder Opus configurável — estáveis cravam 32 kbps) + `CGO_ENABLED=1 go run -tags ntgcalls ./cmd/bot`; Docker: `--build-arg WITH_NTGCALLS=1`. Sem a tag, `VOICE_ENGINE=ntgcalls` falha na subida (sem fallback silencioso). Voltar: `VOICE_ENGINE=gotd`. Bitrate Opus pedido: 192 kbps (log `bitrate_bps`; `NTGCALLS_BITRATE_BPS` troca sem recompilar, ex. 96000). Frames PCM externos de 10 ms paced com timestamp de captura — o sink da lib consome 10 ms e ignora o tamanho entregue, então chunk de 20 ms perdia metade e picotava o áudio (medido em call real). Fim de faixa loga `ntgcalls publishing stats` (frames, late_frames, max_gap_ms). Log da lib filtrado (só WARN/ERROR reais); `NTGCALLS_DEBUG=1` libera INFO/DEBUG da lib.

## 2. Variáveis de ambiente

| Variável | Padrão | Obrigatória | Descrição |
|---|---|---|---|
| `TELEGRAM_BOT_TOKEN` | — | sempre | Token do bot (@BotFather) |
| `FALLEN_API_KEY` | — | não | Chave da FallenAPI via [@FallenApiBot](https://t.me/FallenApiBot) (`/apikey`). Com chave, ela é o provedor **principal**; vazia, fica desligada |
| `FALLEN_API_URL` | `https://api.onegrab.fun` | não | Base da FallenAPI |
| `FALLEN_TIMEOUT_MS` | `30000` | não | Timeout das chamadas FallenAPI e do download do CDN |
| `TYPETUBE_API_KEY` | — | sempre | Chave gratuita via [@TypeTubeBot](https://t.me/TypeTubeBot) — reserva de busca/resolve/download |
| `TYPETUBE_TRANSPORT` | `rest` | não | `rest` (HTTPS) ou `rpc` (TCP persistente da TypeTube) |
| `TYPETUBE_TIMEOUT_MS` | `30000` | não | Timeout das chamadas TypeTube |
| `MODE` / `APP_MODE` | `polling` | não | `polling` ou `webhook` (`MODE` tem precedência) |
| `APP_URL` (alias `WEBHOOK_URL`) | — | no webhook / p/ admin | URL pública HTTPS; webhook em `APP_URL/telegram/webhook`, painel admin em `APP_URL/admin` (também em polling) |
| `PORT` | `8000` | no webhook | Porta interna do servidor webhook (atrás de proxy/túnel) |
| `ASSISTANT_MODE` | auto | não | `gotd`, `rtmp` ou `dryrun` |
| `VOICE_ENGINE` | `gotd` | não | `gotd` (pion, Go puro) ou `ntgcalls` (nativo, CGO+tag; só com `ASSISTANT_MODE=gotd`) |
| `TELEGRAM_APP_ID` (alias `APP_ID`) | — | gotd/rtmp | `api_id` do my.telegram.org |
| `TELEGRAM_APP_HASH` (alias `APP_HASH`) | — | gotd/rtmp | `api_hash` correspondente |
| `TELEGRAM_ASSISTANT_PHONE` (alias `ASSISTANT_PHONE`) | — (pergunta no terminal) | gotd/rtmp (1º login) | Número da conta assistente, formato internacional |
| `ASSISTANT_SESSION_FILE` | `data/session.json` | não | Sessão MTProto da conta legada — **tratar como senha**; entra no pool sem mover |
| `ACCOUNTS_DIR` | `data/accounts` | não | Pool de contas assistentes (accounts.json + sessão por conta, 0700/0600) — **backup = backup das contas** |
| `MUSIC_CACHE_DIR` | `data/cache` | não | Áudios baixados + thumbs (`thumbs/`) |
| `IDLE_LEAVE_SECONDS` | `60` | não | Tempo na call após a fila esvaziar antes de sair/liberar a conta; `0` sai na hora, negativo volta ao padrão; pausado não conta, `/stop` sai na hora |
| `CACHE_MAX_MB` | `500` | não | Teto do cache de áudios em MB; `0`/negativo desliga a limpeza |
| `OWNER_ID` | — | não | ID numérico do dono; libera `/clean` e `/admin`. Vazio = desligado/silencioso |
| `FFMPEG_PATH` / `FFPROBE_PATH` | `ffmpeg` / `ffprobe` | não | Caminhos das ferramentas; sem env explícito, `third_party/ffmpeg/` tem preferência sobre o `PATH` |
| `OPUS_BITRATE` | `192k` | não | Bitrate do transcode Opus (WebRTC) quando não há stream-copy |
| `DOWNLOAD_WORKERS` | `6` | não | Requests Range paralelos no download (chunks de 1 MiB) |

O `.env.example` é o template — copie para `.env` e preencha. Valores no ambiente do processo têm precedência sobre o `.env`.

## 3. Comandos e botões

| Comando | Permissão | Efeito |
|---|---|---|
| `/play <busca\|URL>` (`/p`) | membros | Resolve, baixa e toca/enfileira. Aceita links `youtube.com/watch`, `youtu.be`, `shorts`, `music.youtube.com`, links Spotify/Apple Music/SoundCloud/JioSaavn/Deezer/Tidal/etc. (FallenAPI) e playlists/álbuns (até 25 faixas, primeira página) |
| `/queue`, `/fila` | membros | Painel na visão de fila |
| `/now`, `/agora` | membros | Reabre/atualiza o painel |
| `/skip` | membros | Pula a faixa (e já começa a próxima tocando, mesmo se estava pausado); fila vazia sem loop: avisa “Não tem música na fila” e a atual continua tocando com o player intacto (botão mostra toast); com loop e fila vazia, reinicia a atual |
| `/pause`, `/resume` | membros | Pausa/continua; `/resume` também religa o worker após falha de join |
| `/stop` | membros | Para, limpa a fila e sai da call |
| `/seek <segundos>` | membros | Salta ±segundos (negativo volta) |
| `/richplayer` | membros | Player **principal** em Rich Message (`sendRichMessage`, blocos tipados via gotgbot), criado automaticamente **só quando a reprodução começa** (estado `Playing`/`Paused`, isto é, após o join — nunca em `Preparing`, quando o resultado do join ainda é desconhecido; retries com backoff de 15s após falha de envio; `/now` atualiza) com capa/título/barra original `▰▱` + `pos/total`/fila **dentro da mesma mensagem** num bloco **details nativo** recolhível (resumo `📃 Fila: N faixas`, começa retraída) sem botão inline duplicado: o estado aberto/fechado é do servidor (o toque no resumo é só do cliente e não chega ao bot; cada edição de progresso reenvia `is_open`), e `/queue` força abrir de forma persistente; conteúdo até 5 faixas + "+N faixas na fila — /fila" e os controles (slot único play/pause + loop/skip/stop) `controls …` em fileira única no `reply_markup`, editado em tempo real (`editMessageText` + `rich_message`, coalescido, assinatura anti-edição-igual, progresso a cada ~5s, stop/fim apagam). Capa recusada (envio ou edição) degrada para sem-foto **naquela faixa** sem matar o painel; painel clássico é fallback enquanto nenhum rich existe — ao registrar, o rich **apaga o painel clássico** do chat, e enquanto o rich vive (ou está sendo criado) o clássico **nunca** renderiza (o `/queue` expande a fila do rich em vez de abrir a view clássica). Ao parar (botão ou `/stop`), o chat é marcado como parado **antes** do stop e todo render/edição é suprimido até o próximo `/play` — parar não envia nada |
| `/clean` | dono (`OWNER_ID`) | Limpa todo o cache de áudios gerenciado, preservando tocando/próxima/prefetch/download em andamento; não mexe em fila/sessão/config; responde arquivos/MB liberados. Sem `OWNER_ID` ou para não-dono: silêncio total |
| `/admin` | dono (`OWNER_ID`) | No privado, botão Mini App para `APP_URL/admin` (painel de contas/cache/calls). Sem `APP_URL`, avisa o dono o que falta; não-dono/sem `OWNER_ID`: silêncio total |
| `/start`, `/help` | todos | Ajuda |

Botões do player (só ícones, utilizáveis por qualquer membro; callbacks `controls <ação> <chatID> [id]`) — fileira única, somente estes 4 slots:

```text
[II/▷] [⥁] [‣‣I] [▢]    pausa/retoma (slot único) · loop (replay) · pular · parar
```

Cores (`style` do Bot API): play e pause são **um slot só** — tocando mostra `II` vermelho (`danger`), pausado mostra `▷` verde (`success`); loop e pular azuis (`primary`); parar sempre vermelho. Seek ±30s saiu da fileira (só `/seek`). Na visão `/queue`, cada música vira uma linha de botões `[nº] [título→fonte] [▷ tocar agora] [🗑 excluir]` (até 10 linhas); no rich, a fila é o bloco nativo dentro da mensagem do player, sem botão inline duplicado (estado persistido no servidor, `/queue` força abrir). O botão parar (e o `/stop`) **apagam o player** sem enviar outro.

Comportamentos de UX importantes:

- O **rich player** (principal) nasce sozinho quando a música começa; o painel clássico com thumb só aparece como fallback enquanto nenhum rich foi criado — e mesmo esse **só aparece quando a música começa a tocar**.
- Pedido com algo já tocando **não cria player novo**: o status vira `🎵 “<nome>” foi adicionada à fila` (playlist: `(+N músicas)`) e fica visível; só o `/play` é apagado (se o bot tiver permissão).
- O painel é **reutilizado** entre sessões do worker — só é recriado se o Telegram disser que a mensagem sumiu. Progresso atualiza a cada ~5s, respeitando flood control (`retry after`). Quando a reprodução realmente começa (rich criado/primeiro Playing), o bot apaga a mensagem do `/play` e a de Buscando/Preparando (requer permissão de apagar do bot); no caminho sem-call o mesmo acontece antes da mensagem simples.
- **Sem call aberta** (join falhou com “no active voice chat”): nenhum player é criado/mantido — os painéis são apagados e o bot manda **uma** mensagem simples (“⏳ Nenhuma call de voz ativa… um admin precisa iniciar a chamada e usar /resume”); a faixa continua na fila e o `/resume` (ou um novo `/play`) rearma o aviso. O snapshot não repete a faixa da frente em `Queue` (ela já é a superfície “atual”), então a música não pisca na lista da fila.

## 4. Fluxo de áudio (WebRTC)

```text
/play
  → status "🔍 Buscando... ⏳ Preparando..."
  → Fallen busca o texto no YouTube e resolve links Spotify/Apple/SoundCloud/etc.; link do YouTube resolve na TypeTube
  → join WebRTC começa JÁ no /play, em paralelo com busca+download
     (até 4 tentativas: 1ª de 6s — tende a travar no warm-up NAT/STUN —,
     demais de 12s, Leave entre elas; falha intermediária é INFO
     "join attempt retrying", falha final é WARN + erro no painel)
  → worker: baixa completo tentando a Fallen primeiro (reserva TypeTube em quota/429/5xx/timeout/rede)
     (.part → valida ffprobe → cache/<chave>-fallen.mp3 ou cache/<chave>.webm|.m4a|...)
  → produtor ffmpeg sobe JÁ durante o join (frames bufferizam no canal)
  → tocando: a próxima da fila baixa em segundo plano (prefetch de uma
     faixa só; erro só loga WARN e tenta de novo na vez dela)
  → sender: 1 pacote Opus RTP a cada 20ms (seq/timestamp contínuos na sessão;
     silêncio em pause/buffering/transição)
  → fila vazia: keep-alive de 10 min na call (acorda no próximo /play;
     /stop ou timeout sai da call)
```

- **Provedores:** FallenAPI principal (API do @FallenApiBot, hoje em `api.onegrab.fun`; busca por texto no YouTube via `/api/search` escolhendo o resultado por pontuação de título/cantor contra a consulta — cover/karaokê/ao vivo/remix penalizados quando não pedidos, e sem nenhum resultado compatível a busca cai pra reserva em vez de tocar música sem relação —, resolve links das plataformas dela e baixa, inclusive faixa do YouTube; arquivo tende a MP3, então sempre transcodifica). TypeTube é a reserva (busca/resolve/download); nela, a seleção de stream é maior bitrate, Opus primeiro (stream-copy sem perda quando já é Opus 48 kHz estéreo). Erro de link inválido/não encontrado na Fallen **não** gasta chamada na reserva. O `cdnurl` dela costuma ser um link `t.me/...` (arquivo numa mensagem de canal do Telegram): nesse caso quem baixa é a **conta assistente** via MTProto, então ela precisa conseguir acessar esse canal; sem assistente conectado (dryrun) ou sem acesso, cai pra reserva.
- **Cache por provedor:** arquivo da Fallen fica em `<chave>-fallen.mp3`, sem colidir com o arquivo Opus/AAC da TypeTube da mesma faixa; cache antigo da TypeTube continua válido.
- **Teto do cache:** `CACHE_MAX_MB` (padrão 500; `0` desliga). Na subida e após cada preparo, uma limpeza em segundo plano confere o tamanho: passando do teto, apaga os arquivos menos tocados recentemente (mtime, atualizado a cada cache hit) até voltar a ~metade do teto. Nunca apaga a faixa tocando, a próxima/prefetch, download em andamento nem arquivo tocado nos últimos 10 min; só arquivos gerenciados pelo bot (`<chave>.webm|.m4a|.mp3|.ogg|.audio`, `<chave>-fallen.mp3`) entram na conta — thumbs e arquivos estranhos ficam intactos. Log `cache limpo (teto atingido)` com arquivos apagados/MB liberados/tamanho final.
- **Transcode (quando necessário):** Opus 48 kHz estéreo, `OPUS_BITRATE` (192k), `-application audio -compression_level 10`, frames de 20 ms.
- **Download:** ranges paralelos de 1 MiB (`DOWNLOAD_WORKERS`); arquivos ≤ chunk usariam single-stream — por isso o chunk é pequeno.

## 5. Fluxo RTMP (alternativo)

1. Assistente (admin com manage-calls) obtém URL+chave via `phone.getGroupCallStreamRtmpUrl`.
2. Se não houver chamada ativa, cria com `phone.createGroupCall` (`rtmp_stream=true`); se a ativa for WebRTC, falha com aviso para encerrá-la antes. Se ele criou a chamada, dá `discardGroupCall` ao sair.
3. ffmpeg publica H.264 640×360@15 (vídeo preto) + AAC 256k 44.1k para o ingest; objetos só ouvem (stream mode por chunks).
4. Pause = loop de silêncio/vídeo preto (“hold”); seek/skip/stop reiniciam o processo ffmpeg. A chave fica só em memória.

## 6. Webhook

1. Boot gera secret aleatório (32 bytes → hex) em memória.
2. Sobe o servidor em `:PORT` no path `/telegram/webhook` validando o header `X-Telegram-Bot-Api-Secret-Token`.
3. Registra via `setWebhook` (`APP_URL/telegram/webhook`, secret, `drop_pending_updates`, updates `message`+`callback_query`).
4. O Telegram pode usar no máximo 40 conexões simultâneas (configurado); portas públicas aceitas: 80/88/443/8443/8880 — por isso `PORT` interno fica atrás de proxy/túnel.

## 7. Login do assistente (telefone + código + 2FA)

Só na primeira vez (sem sessão salva): prompt do número (ou `TELEGRAM_ASSISTANT_PHONE`) → código (app/SMS/chamada; `resend` reenvia após o timeout) → senha 2FA oculta (retry em erro) → tratamentos para e-mail exigido/código por e-mail. Número não registrado **não** é criado automaticamente. A sessão salva é reutilizada nos boots seguintes.

## 8. Logs para acompanhar

| Log | Significado |
|---|---|
| `assistant connected` | Assistente logado (gotd) |
| `music bot iniciado (polling\|webhook)` | Updates fluindo |
| `downloading track ... percent/speed_kbps` | Download em andamento (a cada ≥10%) |
| `track prepared` | Download validado e em cache |
| `group call join attempt retrying` | Tentativa de join falhou, retry em seguida (INFO — caminho esperado do warm-up ICE) |
| `group call join failed` / `voice join failed` | Todas as tentativas falharam: não entrou na call (WARN + erro no painel; inicie a VC e use `/resume`) |
| `prefetching next track` / `prefetch ready` | Próxima faixa baixando/baixada em segundo plano |
| `prefetch failed` | Prefetch falhou (WARN); a faixa tenta de novo na vez dela |
| `joined voice chat` (`joined RTMP voice chat`) | Conectado/publicando |
| `playback started (first music frame)` | Áudio fluindo de verdade |
| `pause toggled` / `skip requested` | Cliques/comandos de controle |
| `send panel failed ... Too Many Requests` | Flood do painel — o retry automático respeita o `retry after` |

## 9. Troubleshooting rápido

- **Demora pra tocar:** join e download rodam em paralelo, então compare `joining voice chat`/`busca FallenAPI escolheu faixa` → `track prepared` e `joined voice chat` → `playback started`: o que terminar por último é o gargalo. Download lento = rede/CDN; join lento = ICE/rede (veja `join attempt retrying`); pós-join lento = produtor.
- **Áudio “de lata”/falhado:** CPU disputada ou perda de pacotes no caminho até o SFU. Teste cabo vs Wi-Fi, outra rede/VPS e o modo RTMP como contraste.
- **“voice chat already active in WebRTC mode” (RTMP):** encerre a VC atual e não abra outra — no RTMP quem cria a chamada é o bot.
- **Botão sem resposta:** painéis antigos (callbacks `mb:`) não funcionam mais — use `/now` para abrir um painel novo (`controls …`); a permissão de apagar mensagens do bot só afeta a limpeza de comando/status e a remoção do painel ao parar.
- **Quota FallenAPI (429):** busca/resolve/download caem automaticamente pra TypeTube (log `FallenAPI falhou... usando TypeTube (reserva)`); confira plano/quota no `@FallenApiBot` (`/mykey`). Play de texto = 2 requisições (busca + track). Chave recusada (401/403) não cai pra reserva — corrija `FALLEN_API_KEY`.
- **Quota TypeTube (429):** plano gratuito = 750/dia e 20/min; veja `@TypeTubeBot`. Playlists resolvem as faixas sob demanda para não estourar de uma vez.
- **Login travado:** rode no terminal interativo na primeira vez (código/senha são prompts).

## 10. Build e testes

```bash
go build -o musicbot ./cmd/bot
./musicbot -check        # valida token, Fallen configurada (sem gastar quota), quota TypeTube, ffmpeg/ffprobe e o modo
go test ./...
go vet ./...
```

O binário é estático (`CGO_ENABLED=0`); o ffmpeg continua sendo ferramenta externa. O `Dockerfile` inclui ffmpeg na imagem final e persiste cache/sessão em volumes (`music-cache`, `music-session`).


## Pool de contas e painel admin

- **Pool:** cada grupo adquire uma conta assistente livre (uma call por conta; vários grupos simultâneos). Sem conta livre, a faixa fica na fila com erro visível no painel/log e `/resume` retenta. Conta com sessão revogada/flood sai de circulação e aparece no painel. Download de mídia da OneGrab usa qualquer conta conectada (prefere livre).
- **Migração:** a conta legada (`ASSISTANT_SESSION_FILE`/`TELEGRAM_ASSISTANT_PHONE`) entra no pool sem mover o arquivo; remover a legada apaga o arquivo e não re-migra no restart.
- **Painel:** `GET /admin` (HTML, sem dados) + `/api/admin/*` autenticado por `initData` do Telegram validado no servidor (HMAC com o token do bot, `auth_date` ≤ 24h) e restrito ao `OWNER_ID` — qualquer outro recebe 403. Login de conta nova em 3 passos (número → código → 2FA), estado temporário expirável (10 min), código/senha nunca logados nem persistidos, telefone só mascarado na API, rate limit nos endpoints de login.
- **Player:** barra de progresso com 12 células; nova faixa tocando reenvia o player como mensagem nova (apaga a anterior); loop na mesma faixa não reenvia.
