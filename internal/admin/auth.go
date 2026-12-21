package admin

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrUnauthorized é retornado para qualquer falha de validação do
// initData. O handler responde sempre o mesmo 403 genérico, sem
// distinguir o motivo, para não dar pista a quem estiver sondando.
var ErrUnauthorized = errors.New("admin: initData inválido")

const (
	// maxInitDataAge é a idade máxima aceita do auth_date.
	maxInitDataAge = 24 * time.Hour
	// maxFutureSkew tolera relógio adiantado do cliente/servidor.
	maxFutureSkew = 5 * time.Minute
	// maxInitDataLen limita o tamanho do header aceito.
	maxInitDataLen = 8192
)

// ValidateInitData valida o initData cru de um Telegram Mini App
// conforme a documentação oficial ("Validating data received via the
// Mini App"):
//
//   - secret = HMAC_SHA256(key="WebAppData", msg=bot_token)
//   - hash   = hex(HMAC_SHA256(key=secret, msg=data-check-string)),
//     onde a data-check-string é "chave=valor" de todos os campos
//     exceto o próprio hash, ordenados por chave e unidos por "\n".
//
// Além da assinatura (comparação em tempo constante), exige auth_date
// fresco (no máximo 24h, no máximo 5min no futuro) e user.id igual a
// ownerID. Nenhum campo é confiável antes da assinatura conferir, por
// isso ela é verificada primeiro. now zero usa time.Now().
func ValidateInitData(initData, botToken string, ownerID int64, now time.Time) error {
	if initData == "" || botToken == "" || ownerID == 0 {
		return ErrUnauthorized
	}
	if len(initData) > maxInitDataLen {
		return ErrUnauthorized
	}
	if now.IsZero() {
		now = time.Now()
	}

	values, err := url.ParseQuery(initData)
	if err != nil {
		return ErrUnauthorized
	}
	hash := values.Get("hash")
	if hash == "" {
		return ErrUnauthorized
	}
	// Chave duplicada torna a data-check-string ambígua: rejeita.
	for _, vs := range values {
		if len(vs) != 1 {
			return ErrUnauthorized
		}
	}

	keys := make([]string, 0, len(values))
	for k := range values {
		if k != "hash" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var dcs strings.Builder
	for i, k := range keys {
		if i > 0 {
			dcs.WriteByte('\n')
		}
		dcs.WriteString(k)
		dcs.WriteByte('=')
		dcs.WriteString(values.Get(k))
	}

	secretMAC := hmac.New(sha256.New, []byte("WebAppData"))
	secretMAC.Write([]byte(botToken))
	secret := secretMAC.Sum(nil)

	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(dcs.String()))
	expected := mac.Sum(nil)

	provided, err := hex.DecodeString(hash)
	if err != nil || len(provided) != len(expected) {
		return ErrUnauthorized
	}
	if subtle.ConstantTimeCompare(provided, expected) != 1 {
		return ErrUnauthorized
	}

	// Assinatura ok: agora auth_date e user são confiáveis.
	authRaw := values.Get("auth_date")
	if authRaw == "" {
		return ErrUnauthorized
	}
	authUnix, err := strconv.ParseInt(authRaw, 10, 64)
	if err != nil {
		return ErrUnauthorized
	}
	nowUnix := now.Unix()
	if authUnix > nowUnix+int64(maxFutureSkew/time.Second) {
		return ErrUnauthorized
	}
	if nowUnix-authUnix > int64(maxInitDataAge/time.Second) {
		return ErrUnauthorized
	}

	var user struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(values.Get("user")), &user); err != nil {
		return ErrUnauthorized
	}
	if user.ID == 0 || user.ID != ownerID {
		return ErrUnauthorized
	}
	return nil
}
