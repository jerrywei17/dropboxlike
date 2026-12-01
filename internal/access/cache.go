package access

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// CacheTTL bounds how long a cached role lives (design.md §8.2).
	CacheTTL     = 60 * time.Second
	cacheTimeout = 500 * time.Millisecond
	notMember    = "-"
)

func genKey(nsID int64) string { return "dbx:rolegen:" + strconv.FormatInt(nsID, 10) }

func roleKey(nsID, userID int64) string {
	return "dbx:role:" + strconv.FormatInt(nsID, 10) + ":" + strconv.FormatInt(userID, 10)
}

// Roles checks roles through a Redis cache (design.md §8.2). Each
// namespace has a generation counter; a cached value is "<gen>:<role>"
// and counts only while its generation is current. Membership changes
// bump the generation after they commit, so a reader that loaded an old
// role from PostgreSQL before the change cannot leave it in the cache: it
// writes it under the old generation.
//
// Without Redis, or when Redis fails, every check reads PostgreSQL.
type Roles struct {
	DB    Querier
	Redis *redis.Client // nil: no cache
	Log   *slog.Logger
}

// Check is the cached form of the package-level Check.
func (c *Roles) Check(ctx context.Context, userID, nsID int64, write bool) (Role, error) {
	r, err := c.role(ctx, userID, nsID)
	if err != nil {
		return "", err
	}
	return decide(r, write)
}

func (c *Roles) role(ctx context.Context, userID, nsID int64) (Role, error) {
	if c.Redis == nil {
		return lookup(ctx, c.DB, userID, nsID)
	}
	rctx, cancel := context.WithTimeout(ctx, cacheTimeout)
	defer cancel()
	vals, err := c.Redis.MGet(rctx, genKey(nsID), roleKey(nsID, userID)).Result()
	if err != nil {
		return lookup(ctx, c.DB, userID, nsID)
	}
	gen := "0"
	if g, ok := vals[0].(string); ok {
		gen = g
	}
	if v, ok := vals[1].(string); ok {
		if g, role, ok := strings.Cut(v, ":"); ok && g == gen {
			if role == notMember {
				return "", nil
			}
			return Role(role), nil
		}
	}
	r, err := lookup(ctx, c.DB, userID, nsID)
	if err != nil {
		return "", err
	}
	v := string(r)
	if r == "" {
		v = notMember
	}
	_ = c.Redis.Set(rctx, roleKey(nsID, userID), gen+":"+v, CacheTTL).Err()
	return r, nil
}

// Invalidate drops the cached roles of the namespaces. Call it after the
// membership change has committed. A failure is logged: the old roles
// then live at most CacheTTL.
func (c *Roles) Invalidate(ctx context.Context, nsIDs ...int64) {
	if c == nil || c.Redis == nil || len(nsIDs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	pipe := c.Redis.Pipeline()
	for _, ns := range nsIDs {
		pipe.Incr(ctx, genKey(ns))
	}
	if _, err := pipe.Exec(ctx); err != nil && c.Log != nil {
		c.Log.WarnContext(ctx, "role cache invalidation failed; old roles live until they expire", "err", err)
	}
}
