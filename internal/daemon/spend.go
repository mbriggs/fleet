package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

// Spend adds up what runs used today and in the days before it, that many days in all.
func (d *Daemon) Spend(ctx context.Context, caller fleet.Caller, days int, now time.Time) (fleet.Spend, error) {
	if err := caller.RequireDispatch(); err != nil {
		return fleet.Spend{}, err
	}
	if days < 1 || days > fleet.SpendDays {
		return fleet.Spend{}, fleet.InvalidInput(fmt.Sprintf("days must be from 1 to %d", fleet.SpendDays))
	}
	y, m, day := now.Date()
	return d.db.Spend(ctx, time.Date(y, m, day-days+1, 0, 0, 0, 0, now.Location()))
}
