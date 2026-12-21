package main

import (
	"musicbot/internal/accounts"
	"musicbot/internal/admin"
	"musicbot/internal/music"
	"musicbot/internal/player"
)

// Adapters between the admin miniapp package (its own view types) and
// the real pool/cache/player. Pool errors are already PT and secret-
// free (phone only masked), so they surface as admin UserErrors.

type adminAccounts struct{ pool *accounts.Pool }

func convAccount(v accounts.AccountView) admin.AccountView {
	out := admin.AccountView{
		ID: v.ID, Name: v.Name, Username: v.Username,
		PhoneMasked: v.PhoneMasked, State: string(v.State),
		ChatID: v.ChatID, Legacy: v.Legacy, Error: v.Error,
	}
	if !v.CreatedAt.IsZero() {
		t := v.CreatedAt
		out.CreatedAt = &t
	}
	return out
}

func convLogin(v accounts.LoginView) admin.LoginView {
	out := admin.LoginView{
		ID: v.ID, Step: v.Step, PhoneMasked: v.PhoneMasked,
		Hint: v.Hint, Error: v.Error,
	}
	if v.Account != nil {
		acc := convAccount(*v.Account)
		out.Account = &acc
	}
	return out
}

func (a adminAccounts) List() []admin.AccountView {
	if a.pool == nil {
		return nil
	}
	views := a.pool.List()
	out := make([]admin.AccountView, 0, len(views))
	for _, v := range views {
		out = append(out, convAccount(v))
	}
	return out
}

func (a adminAccounts) StartLogin(phone, replaceID string) (admin.LoginView, error) {
	v, err := a.pool.StartLogin(phone, replaceID)
	if err != nil {
		return admin.LoginView{}, admin.NewUserError(err.Error())
	}
	return convLogin(v), nil
}

func (a adminAccounts) SubmitCode(id, code string) (admin.LoginView, error) {
	v, err := a.pool.SubmitCode(id, code)
	if err != nil {
		return admin.LoginView{}, admin.NewUserError(err.Error())
	}
	return convLogin(v), nil
}

func (a adminAccounts) SubmitPassword(id, pwd string) (admin.LoginView, error) {
	v, err := a.pool.SubmitPassword(id, pwd)
	if err != nil {
		return admin.LoginView{}, admin.NewUserError(err.Error())
	}
	return convLogin(v), nil
}

func (a adminAccounts) CancelLogin(id string) error {
	if err := a.pool.CancelLogin(id); err != nil {
		return admin.NewUserError(err.Error())
	}
	return nil
}

func (a adminAccounts) Remove(id string, force bool) error {
	if err := a.pool.Remove(id, force); err != nil {
		return admin.NewUserError(err.Error())
	}
	return nil
}

type adminCache struct{ svc *music.Service }

func (c adminCache) Status() (int64, int64, int) { return c.svc.CacheStatus() }
func (c adminCache) Clean() (int, int64, int)    { return c.svc.CleanCache() }

type adminCalls struct{ players *player.Manager }

func (c adminCalls) ActiveCalls() []admin.CallView {
	snaps := c.players.ActiveCalls()
	out := make([]admin.CallView, 0, len(snaps))
	for _, snap := range snaps {
		v := admin.CallView{
			ChatID: snap.ChatID, Title: snap.CurrentTitle,
			Artist: snap.CurrentArtist, State: string(snap.State),
			PositionSec: int64(snap.Position.Seconds()),
			QueueLen:    len(snap.Queue),
		}
		if snap.Current != nil {
			v.DurationSec = int64(snap.Current.Duration.Seconds())
		}
		out = append(out, v)
	}
	return out
}
