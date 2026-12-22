// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2020-present Datadog, Inc.

//go:build ec2

package listeners

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/databasemonitoring/aws"
	awsaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestDBMAuroraListener(t *testing.T) {
	testCases := []struct {
		name                  string
		config                aws.Config
		numDiscoveryIntervals int
		initialServices       map[string]Service
		rdsClientConfigurer   mockRdsClientConfigurer
		expectedServices      []*DBMAuroraService
		expectedDelServices   []*DBMAuroraService
	}{
		{
			name: "GetAuroraClustersFromTags context deadline exceeded produces no services",
			config: aws.Config{
				DiscoveryInterval: 1,
				QueryTimeout:      1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
			},
			numDiscoveryIntervals: 0,
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				k.EXPECT().GetAuroraClustersFromTags(contextWithTimeout(1*time.Second), []string{defaultADTag}).DoAndReturn(
					func(ctx context.Context, _ []string) ([]types.DBCluster, error) {
						<-ctx.Done()
						return nil, ctx.Err()
					}).AnyTimes()
			},
			expectedServices:    []*DBMAuroraService{},
			expectedDelServices: []*DBMAuroraService{},
		},
		{
			name: "GetAuroraClusterEndpoints context deadline exceeded produces no services",
			config: aws.Config{
				DiscoveryInterval: 1,
				QueryTimeout:      1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
			},
			numDiscoveryIntervals: 0,
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				gomock.InOrder(
					k.EXPECT().GetAuroraClustersFromTags(gomock.Any(), []string{defaultADTag}).Return([]types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, nil).AnyTimes(),
					k.EXPECT().GetAuroraClusterEndpoints(contextWithTimeout(1*time.Second), []types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, aws.Config{
						DiscoveryInterval: 1,
						QueryTimeout:      1,
						Region:            "us-east-1",
						Tags:              []string{defaultADTag},
						DbmTag:            defaultDbmTag,
					}).DoAndReturn(
						func(ctx context.Context, _ []types.DBCluster, _ aws.Config) ([]aws.Instance, error) {
							<-ctx.Done()
							return nil, ctx.Err()
						}).AnyTimes(),
				)

			},
			expectedServices:    []*DBMAuroraService{},
			expectedDelServices: []*DBMAuroraService{},
		},
		{
			name: "GetAuroraClustersFromTags error produces no services",
			config: aws.Config{
				DiscoveryInterval: 1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
			},
			numDiscoveryIntervals: 0,
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				k.EXPECT().GetAuroraClustersFromTags(gomock.Any(), []string{defaultADTag}).Return(nil, errors.New("big bad error")).AnyTimes()
			},
			expectedServices:    []*DBMAuroraService{},
			expectedDelServices: []*DBMAuroraService{},
		},
		{
			name: "GetAuroraClusterEndpoints error produces no services",
			config: aws.Config{
				DiscoveryInterval: 1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
			},
			numDiscoveryIntervals: 0,
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				gomock.InOrder(
					k.EXPECT().GetAuroraClustersFromTags(gomock.Any(), []string{defaultADTag}).Return([]types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, nil).AnyTimes(),
					k.EXPECT().GetAuroraClusterEndpoints(gomock.Any(), []types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, aws.Config{
						DiscoveryInterval: 1,
						Region:            "us-east-1",
						Tags:              []string{defaultADTag},
						DbmTag:            defaultDbmTag,
					}).Return(nil, errors.New("big bad error")).AnyTimes(),
				)
			},
			expectedServices:    []*DBMAuroraService{},
			expectedDelServices: []*DBMAuroraService{},
		},
		{
			name: "single endpoint discovered and created",
			config: aws.Config{
				DiscoveryInterval: 1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
			},
			numDiscoveryIntervals: 1,
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				k.EXPECT().GetAuroraClustersFromTags(gomock.Any(), []string{defaultADTag}).Return([]types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, nil).AnyTimes()
				k.EXPECT().GetAuroraClusterEndpoints(gomock.Any(), []types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, aws.Config{
					DiscoveryInterval: 1,
					Region:            "us-east-1",
					Tags:              []string{defaultADTag},
					DbmTag:            defaultDbmTag,
				}).Return(
					[]aws.Instance{
						{
							ClusterID:  "my-cluster-1",
							Endpoint:   "my-endpoint",
							Port:       5432,
							IamEnabled: true,
							Engine:     "aurora-postgresql",
							DbmEnabled: true,
						},
					}, nil).AnyTimes()
			},
			expectedServices: []*DBMAuroraService{
				{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "d3aed5855856081b",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						ID:         "",
						ClusterID:  "my-cluster-1",
						Endpoint:   "my-endpoint",
						Port:       5432,
						IamEnabled: true,
						Engine:     "aurora-postgresql",
						DbmEnabled: true,
					},
				},
			},
			expectedDelServices: []*DBMAuroraService{},
		},
		{
			name: "single endpoint discovered and created with global DB view tag",
			config: aws.Config{
				DiscoveryInterval: 1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
				GlobalViewDbTag:   "datadoghq.com/globalview",
			},
			numDiscoveryIntervals: 1,
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				k.EXPECT().GetAuroraClustersFromTags(gomock.Any(), []string{defaultADTag}).Return([]types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, nil).AnyTimes()
				k.EXPECT().GetAuroraClusterEndpoints(gomock.Any(), []types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, aws.Config{
					DiscoveryInterval: 1,
					Region:            "us-east-1",
					Tags:              []string{defaultADTag},
					DbmTag:            defaultDbmTag,
					GlobalViewDbTag:   "datadoghq.com/globalview",
				}).Return(
					[]aws.Instance{
						{
							ClusterID:    "my-cluster-1",
							Endpoint:     "my-endpoint",
							Port:         5432,
							IamEnabled:   true,
							Engine:       "aurora-postgresql",
							DbmEnabled:   true,
							GlobalViewDb: "mydb",
						},
					}, nil).AnyTimes()
			},
			expectedServices: []*DBMAuroraService{
				{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "d3aed5855856081b",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						ID:           "",
						ClusterID:    "my-cluster-1",
						Endpoint:     "my-endpoint",
						Port:         5432,
						IamEnabled:   true,
						Engine:       "aurora-postgresql",
						DbmEnabled:   true,
						GlobalViewDb: "mydb",
					},
				},
			},
			expectedDelServices: []*DBMAuroraService{},
		},
		{
			name: "multiple endpoints discovered from single cluster and created",
			config: aws.Config{
				DiscoveryInterval: 1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
			},
			numDiscoveryIntervals: 1,
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				k.EXPECT().GetAuroraClustersFromTags(gomock.Any(), []string{defaultADTag}).Return([]types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, nil).AnyTimes()
				k.EXPECT().GetAuroraClusterEndpoints(gomock.Any(), []types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, aws.Config{
					DiscoveryInterval: 1,
					Region:            "us-east-1",
					Tags:              []string{defaultADTag},
					DbmTag:            defaultDbmTag,
				}).Return(
					[]aws.Instance{
						{
							ClusterID:  "my-cluster-1",
							Endpoint:   "my-endpoint",
							Port:       5432,
							IamEnabled: true,
							Engine:     "aurora-postgresql",
						},
						{
							ClusterID:  "my-cluster-1",
							Endpoint:   "foo-endpoint",
							Port:       5432,
							IamEnabled: true,
							Engine:     "aurora-postgresql",
						},
						{
							ClusterID:  "my-cluster-1",
							Endpoint:   "bar-endpoint",
							Port:       5444,
							IamEnabled: false,
							Engine:     "aurora-postgresql",
						},
					}, nil).AnyTimes()
			},
			expectedServices: []*DBMAuroraService{
				{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "d3aed5855856081b",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						ID:         "",
						ClusterID:  "my-cluster-1",
						Endpoint:   "my-endpoint",
						Port:       5432,
						IamEnabled: true,
						Engine:     "aurora-postgresql",
					},
				},
				{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "c1a598726abccafd",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						ID:         "",
						ClusterID:  "my-cluster-1",
						Endpoint:   "foo-endpoint",
						Port:       5432,
						IamEnabled: true,
						Engine:     "aurora-postgresql",
					},
				},
				{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "dacd2f810de26cd4",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						ID:         "",
						ClusterID:  "my-cluster-1",
						Endpoint:   "bar-endpoint",
						Port:       5444,
						IamEnabled: false,
						Engine:     "aurora-postgresql",
					},
				},
			},
			expectedDelServices: []*DBMAuroraService{},
		},
		{
			name: "previously discovered services are deleted when no clusters found",
			config: aws.Config{
				DiscoveryInterval: 1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
			},
			numDiscoveryIntervals: 0,
			initialServices: map[string]Service{
				"f7fee36c58e3da8a": &DBMAuroraService{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "f7fee36c58e3da8a",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						Endpoint:   "my-endpoint",
						Port:       5432,
						IamEnabled: true,
						Engine:     "aurora-postgresql",
						DbmEnabled: true,
					},
				},
			},
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				k.EXPECT().GetAuroraClustersFromTags(gomock.Any(), []string{defaultADTag}).Return([]types.DBCluster{}, nil).AnyTimes()
				k.EXPECT().GetAuroraClusterEndpoints(gomock.Any(), []types.DBCluster{}, gomock.Any()).Return(nil, nil).AnyTimes()
			},
			expectedServices: []*DBMAuroraService{},
			expectedDelServices: []*DBMAuroraService{
				{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "f7fee36c58e3da8a",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						Endpoint:   "my-endpoint",
						Port:       5432,
						IamEnabled: true,
						Engine:     "aurora-postgresql",
						DbmEnabled: true,
					},
				},
			},
		},
		{
			// When an instance's non-hashed fields change (DbmEnabled, DbName,
			// GlobalViewDb), the listener should detect the change and emit a
			// delete + re-create so autodiscovery picks up the new configuration.
			name: "changed non-hashed instance fields are picked up on rediscovery",
			config: aws.Config{
				DiscoveryInterval: 1,
				Region:            "us-east-1",
				Tags:              []string{defaultADTag},
				DbmTag:            defaultDbmTag,
			},
			numDiscoveryIntervals: 0,
			initialServices: map[string]Service{
				"f7fee36c58e3da8a": &DBMAuroraService{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "f7fee36c58e3da8a",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						Endpoint:   "my-endpoint",
						ClusterID:  "my-cluster-1",
						Port:       5432,
						IamEnabled: true,
						Engine:     "aurora-postgresql",
						DbmEnabled: true,
						DbName:     "",
					},
				},
			},
			rdsClientConfigurer: func(k *aws.MockRdsClient) {
				k.EXPECT().GetAuroraClustersFromTags(gomock.Any(), []string{defaultADTag}).Return([]types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, nil).AnyTimes()
				k.EXPECT().GetAuroraClusterEndpoints(gomock.Any(), []types.DBCluster{{DBClusterIdentifier: awsaws.String("my-cluster-1")}}, aws.Config{
					DiscoveryInterval: 1,
					Region:            "us-east-1",
					Tags:              []string{defaultADTag},
					DbmTag:            defaultDbmTag,
				}).Return(
					[]aws.Instance{
						{
							Endpoint:   "my-endpoint",
							ClusterID:  "my-cluster-1",
							Port:       5432,
							IamEnabled: true,
							Engine:     "aurora-postgresql",
							DbmEnabled: false,
							DbName:     "mydb",
						},
					}, nil).AnyTimes()
			},
			// Only the updated service should be emitted as new
			expectedServices: []*DBMAuroraService{
				{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "d3aed5855856081b",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						Endpoint:   "my-endpoint",
						ClusterID:  "my-cluster-1",
						Port:       5432,
						IamEnabled: true,
						Engine:     "aurora-postgresql",
						DbmEnabled: false,
						DbName:     "mydb",
					},
				},
			},
			// The original service should be deleted
			expectedDelServices: []*DBMAuroraService{
				{
					adIdentifier: dbmPostgresAuroraADIdentifier,
					entityID:     "f7fee36c58e3da8a",
					checkName:    "postgres",
					clusterID:    "my-cluster-1",
					region:       "us-east-1",
					instance: &aws.Instance{
						Endpoint:   "my-endpoint",
						ClusterID:  "my-cluster-1",
						Port:       5432,
						IamEnabled: true,
						Engine:     "aurora-postgresql",
						DbmEnabled: true,
						DbName:     "",
					},
				},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				newSvc := make(chan Service, 10)
				delSvc := make(chan Service, 10)
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				mockConfig := configmock.New(t)
				mockConfig.SetInTest("autodiscover_aurora_clusters", map[string]interface{}{"discovery_interval": tc.config.DiscoveryInterval, "query_timeout": tc.config.QueryTimeout, "region": tc.config.Region, "tags": tc.config.Tags, "dbm_tag": tc.config.DbmTag, "global_view_db_tag": tc.config.GlobalViewDbTag})

				mockAWSClient := aws.NewMockRdsClient(ctrl)
				tc.rdsClientConfigurer(mockAWSClient)
				ticks := make(chan time.Time, 1)
				l := newDBMAuroraListener(tc.config, mockAWSClient, ticks)
				if tc.initialServices != nil {
					l.(*DBMAuroraListener).services = tc.initialServices
				}
				l.Listen(newSvc, delSvc, make(chan ServiceUpdate, 10))
				// execute loop
				for i := 0; i < tc.numDiscoveryIntervals; i++ {
					ticks <- time.Now()
				}

				synctest.Wait()

				// shutdown service, and get output from channels
				l.Stop()
				close(newSvc)
				close(delSvc)

				// assert that the expected new services were created
				createdServices := make([]*DBMAuroraService, 0)
				for newService := range newSvc {
					dbmAuroraService, ok := newService.(*DBMAuroraService)
					if !ok {
						require.Fail(t, "received service of incorrect type on service chan")
					}
					createdServices = append(createdServices, dbmAuroraService)
				}
				assert.Equal(t, len(tc.expectedServices), len(createdServices))
				assert.ElementsMatch(t, tc.expectedServices, createdServices)

				// assert that the expected deleted services were created
				deletedServices := make([]*DBMAuroraService, 0)
				for delService := range delSvc {
					dbmAuroraService, ok := delService.(*DBMAuroraService)
					if !ok {
						require.Fail(t, "received service of incorrect type on service chan")
					}
					deletedServices = append(deletedServices, dbmAuroraService)
				}
				assert.Equal(t, len(tc.expectedDelServices), len(deletedServices))
				assert.ElementsMatch(t, tc.expectedDelServices, deletedServices)
			})
		})
	}
}

func TestDBMAuroraStopWithBlockedServiceSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := aws.NewMockRdsClient(gomock.NewController(t))
		clusters := []types.DBCluster{{DBClusterIdentifier: awsaws.String("cluster")}}
		client.EXPECT().GetAuroraClustersFromTags(gomock.Any(), gomock.Any()).Return(clusters, nil)
		client.EXPECT().GetAuroraClusterEndpoints(gomock.Any(), clusters, gomock.Any()).Return(
			[]aws.Instance{{ClusterID: "cluster", Engine: "aurora-postgresql"}}, nil)
		listener := newDBMAuroraListener(aws.Config{QueryTimeout: 1}, client, make(chan time.Time))
		listener.Listen(make(chan Service), make(chan Service), make(chan ServiceUpdate))
		synctest.Wait()
		// With no receiver, Stop must unblock the service send.
		listener.Stop()
	})
}

func TestGetExtraAuroraConfig(t *testing.T) {
	testCases := []struct {
		service       *DBMAuroraService
		expectedExtra map[string]string
	}{
		{
			service: &DBMAuroraService{
				adIdentifier: dbmPostgresAuroraADIdentifier,
				entityID:     "f7fee36c58e3da8a",
				checkName:    "postgres",
				clusterID:    "my-cluster-1",
				region:       "us-east-1",
				instance: &aws.Instance{
					ID:         "",
					Endpoint:   "my-endpoint",
					Port:       5432,
					IamEnabled: true,
					Engine:     "aurora-postgresql",
					DbName:     "app",
					DbmEnabled: true,
				},
			},
			expectedExtra: map[string]string{
				"dbname":                         "app",
				"region":                         "us-east-1",
				"managed_authentication_enabled": "true",
				"dbclusteridentifier":            "my-cluster-1",
				"dbm":                            "true",
			},
		},
	}

	for _, tc := range testCases {
		for key, value := range tc.expectedExtra {
			v, err := tc.service.GetExtraConfig(key)
			assert.NoError(t, err)
			assert.Equal(t, value, v)
		}
	}
}

func TestDBMAuroraServiceGetTags(t *testing.T) {
	svc := &DBMAuroraService{instance: &aws.Instance{Tags: []string{"team:payments", "tribe:money"}}}

	tags, err := svc.GetTags()
	require.NoError(t, err)
	assert.Equal(t, []string{"team:payments", "tribe:money"}, tags)

	tags, err = svc.GetTagsWithCardinality("low")
	require.NoError(t, err)
	assert.Equal(t, []string{"team:payments", "tribe:money"}, tags)

	// A changed tag has to be seen as an update of the service, so that the check is rescheduled.
	assert.False(t, svc.Equal(&DBMAuroraService{instance: &aws.Instance{Tags: []string{"team:growth", "tribe:money"}}}))
}
