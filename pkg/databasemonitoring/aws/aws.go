// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2020-present Datadog, Inc.

//go:build ec2

// Package aws contains database-monitoring specific RDS discovery logic
package aws

import (
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/rds/types"
)

// Instance represents an Aurora or RDS instance
type Instance struct {
	ID           string
	ClusterID    string
	Endpoint     string
	Port         int32
	IamEnabled   bool
	Engine       string
	DbName       string
	GlobalViewDb string
	DbmEnabled   bool
	// Tags are the AWS tags selected by Config.ForwardTags, as sorted "key:value" strings
	Tags []string
}

// dbNameFromEngine returns the default database name for a given engine type
func dbNameFromEngine(engine string) (string, error) {
	switch engine {
	case mysqlEngine:
		fallthrough
	case auroraMysqlEngine:
		return "mysql", nil
	case postgresEngine:
		fallthrough
	case auroraPostgresqlEngine:
		return "postgres", nil
	default:
		return "", fmt.Errorf("unsupported engine type: %s", engine)
	}
}

func makeInstance(db types.DBInstance, cluster *types.DBCluster, config Config) (*Instance, error) {
	if db.Endpoint == nil || db.Endpoint.Address == nil {
		return nil, fmt.Errorf("DBInstance %v missing endpoint", db)
	}
	// Add to list of instances for the cluster
	instance := Instance{
		Endpoint: *db.Endpoint.Address,
	}

	if db.DBInstanceIdentifier != nil {
		instance.ID = *db.DBInstanceIdentifier
	}

	// Set the cluster ID if it is present
	if db.DBClusterIdentifier != nil {
		instance.ClusterID = *db.DBClusterIdentifier
	}

	// Set if IAM is configured for the endpoint
	if db.IAMDatabaseAuthenticationEnabled != nil {
		instance.IamEnabled = *db.IAMDatabaseAuthenticationEnabled
	}
	// Set the port, if it is known
	if db.Endpoint.Port != nil {
		instance.Port = *db.Endpoint.Port
	}
	if db.Engine != nil {
		instance.Engine = *db.Engine
	}
	if db.DBName != nil {
		instance.DbName = *db.DBName
	} else {
		if db.Engine != nil {
			defaultDBName, err := dbNameFromEngine(*db.Engine)
			if err != nil {
				return nil, fmt.Errorf("error getting default db name from engine: %v", err)
			}

			instance.DbName = defaultDBName
		} else {
			// This should never happen, as engine is a required field in the API
			// but we should handle it.
			return nil, fmt.Errorf("engine is nil for instance %v", db)
		}
	}

	// If the instance is part of a cluster, fallback to the cluster's tags for the global view db and dbm enabled
	var instanceGlobalViewDb string
	var instanceDbmEnabled bool
	for _, tag := range db.TagList {
		tagString := ""
		if tag.Key != nil {
			tagString += *tag.Key
		}
		if tag.Value != nil {
			tagString += ":" + *tag.Value
		}
		if tag.Key != nil && *tag.Key == config.GlobalViewDbTag && tag.Value != nil {
			instanceGlobalViewDb = *tag.Value
		}
		if tagString == config.DbmTag {
			instanceDbmEnabled = true
		}
	}
	var clusterGlobalViewDb string
	var clusterDbmEnabled bool
	if cluster != nil {
		for _, tag := range cluster.TagList {
			tagString := ""
			if tag.Key != nil {
				tagString += *tag.Key
			}
			if tag.Value != nil {
				tagString += ":" + *tag.Value
			}
			if tag.Key != nil && *tag.Key == config.GlobalViewDbTag && tag.Value != nil {
				clusterGlobalViewDb = *tag.Value
			}
			if tagString == config.DbmTag {
				clusterDbmEnabled = true
			}
		}
	}

	if instanceGlobalViewDb == "" {
		instance.GlobalViewDb = clusterGlobalViewDb
	} else {
		instance.GlobalViewDb = instanceGlobalViewDb
	}
	if !instanceDbmEnabled {
		instance.DbmEnabled = clusterDbmEnabled
	} else {
		instance.DbmEnabled = instanceDbmEnabled
	}

	var clusterTags []types.Tag
	if cluster != nil {
		clusterTags = cluster.TagList
	}
	instance.Tags = forwardedTags(db.TagList, clusterTags, config.ForwardTags)

	return &instance, nil
}

// forwardedTags returns the instance and cluster tags whose key is in keys, as "key:value" strings.
// Keys match case-insensitively and are lowercased in the result. A key set on the instance overrides
// the same key on the cluster. The result is sorted, because AWS does not guarantee the order of tags
// and a change of order would otherwise look like a change to the instance.
func forwardedTags(instanceTags, clusterTags []types.Tag, keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[strings.ToLower(key)] = struct{}{}
	}

	var tags []string
	onInstance := make(map[string]struct{})
	for _, tag := range instanceTags {
		key, value, ok := selectTag(tag, wanted)
		if !ok {
			continue
		}
		onInstance[key] = struct{}{}
		tags = append(tags, key+":"+value)
	}
	for _, tag := range clusterTags {
		key, value, ok := selectTag(tag, wanted)
		if !ok {
			continue
		}
		if _, overridden := onInstance[key]; !overridden {
			tags = append(tags, key+":"+value)
		}
	}

	slices.Sort(tags)
	return slices.Compact(tags)
}

// selectTag returns the lowercased key and the value of the tag, and whether the tag has a value and
// its key is wanted.
func selectTag(tag types.Tag, wanted map[string]struct{}) (string, string, bool) {
	if tag.Key == nil || tag.Value == nil || *tag.Value == "" {
		return "", "", false
	}
	key := strings.ToLower(*tag.Key)
	_, ok := wanted[key]
	return key, *tag.Value, ok
}
