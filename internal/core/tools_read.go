package core

import (
	"context"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
)

func listInstances(ctx context.Context, s *Service, a Args) (map[string]any, error) {
	team := a.String("team")
	list, err := s.gw.List(ctx, cluster.KindCluster, Namespace(team))
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, o := range list {
		if managed(o) {
			out = append(out, describe(o))
		}
	}
	return map[string]any{"team": team, "instances": out}, nil
}

func getInstance(ctx context.Context, s *Service, a Args) (map[string]any, error) {
	team, name := a.String("team"), a.String("instance")
	o, err := s.instance(ctx, team, name)
	if err != nil {
		return nil, err
	}
	dbs, err := s.databasesOf(ctx, team, name)
	if err != nil {
		return nil, err
	}
	out := describe(o)
	out["team"] = team
	out["users"] = describeUsers(o)
	out["databases"] = describeDatabases(dbs)
	return out, nil
}

func getQuota(ctx context.Context, s *Service, a Args) (map[string]any, error) {
	team := a.String("team")
	limit, err := s.opts.Quotas.LimitsOf(team)
	if err != nil {
		return nil, err
	}
	used, err := s.usage(ctx, team)
	if err != nil {
		return nil, err
	}
	return map[string]any{"team": team, "limit": limit.Map(), "used": used.Map(), "per_instance": s.opts.Platform.Map()}, nil
}

func listBackups(ctx context.Context, s *Service, a Args) (map[string]any, error) {
	team, name := a.String("team"), a.String("instance")
	o, err := s.instance(ctx, team, name)
	if err != nil {
		return nil, err
	}
	list, err := s.backupsOf(ctx, team, o)
	if err != nil {
		return nil, err
	}
	return map[string]any{"team": team, "instance": name, "backups": describeBackups(list)}, nil
}

func readAuditLog(_ context.Context, s *Service, a Args) (map[string]any, error) {
	limit, ok := a.Int("limit")
	if !ok || limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	entries := s.audit.Last(int(limit), a.String("team"))
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, e)
	}
	return map[string]any{"entries": out}, nil
}
