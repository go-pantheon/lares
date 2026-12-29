package data

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/go-pantheon/fabrica-kit/trace/tracepg"
	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/fabrica-util/data/redis"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	goredis "github.com/redis/go-redis/v9"
)

type Data struct {
	Pdb *pg.DB
	Rdb goredis.UniversalClient

	noticeOnce sync.Once
	noticeErr  error
}

func NewData(c *conf.Data) (d *Data, cleanup func(), err error) {
	database := c.GetPostgresql().GetDatabase()
	if strings.TrimSpace(database) == "" {
		return nil, nil, errors.New("postgresql database is required")
	}

	if c.GetRedis() == nil {
		return nil, nil, errors.New("redis configuration is required")
	}

	var (
		rdb        goredis.UniversalClient
		closeRedis func()
	)

	if c.Redis.Cluster {
		rdb, closeRedis, err = redis.NewCluster(&goredis.ClusterOptions{
			Addrs:                 []string{c.Redis.Addr},
			Password:              c.Redis.Password,
			DialTimeout:           c.Redis.DialTimeout.AsDuration(),
			WriteTimeout:          c.Redis.WriteTimeout.AsDuration(),
			ReadTimeout:           c.Redis.ReadTimeout.AsDuration(),
			ContextTimeoutEnabled: true,
		})
	} else {
		rdb, closeRedis, err = redis.NewStandalone(&goredis.Options{
			Addr:                  c.Redis.Addr,
			Password:              c.Redis.Password,
			DialTimeout:           c.Redis.DialTimeout.AsDuration(),
			WriteTimeout:          c.Redis.WriteTimeout.AsDuration(),
			ReadTimeout:           c.Redis.ReadTimeout.AsDuration(),
			ContextTimeoutEnabled: true,
		})
	}

	if err != nil {
		if closeRedis != nil {
			closeRedis()
		}

		return nil, nil, err
	}

	pdb, cleanupPg, err := tracepg.NewDB(context.Background(), tracepg.DefaultPostgreSQLConfig(pg.Config{
		DSN:    c.Postgresql.Source,
		DBName: database,
	}))
	if err != nil {
		closeRedis()

		return nil, nil, err
	}

	d = &Data{
		Pdb: pdb,
		Rdb: rdb,
	}

	combinedCleanup := func() {
		closeRedis()
		cleanupPg()
	}

	return d, combinedCleanup, nil
}
