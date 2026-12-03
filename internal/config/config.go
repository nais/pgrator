package config

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/sethvargo/go-envconfig"
	"k8s.io/apimachinery/pkg/util/validation"
)

const uidLength = 36 // Length of a Kubernetes object UID

type Config struct {
	MetricsCertPath string `env:"METRICS_CERT_PATH" yaml:"metricsCertPath"`

	GoogleProjectID string `env:"GOOGLE_PROJECT_ID" yaml:"googleProjectID"`

	// APIServerIP is the CIDR of the Kubernetes API server, used to allow egress
	// from CNPG pods (which must reach the API server) through their NetworkPolicy.
	APIServerIP string `env:"API_SERVER_IP" yaml:"apiServerIP"`

	DryRun      bool `env:"DRY_RUN" yaml:"dryRun"`
	Development bool `env:"DEVELOPMENT" yaml:"development"`

	LeaderElectionEnabled bool `env:"LEADER_ELECTION_ENABLED" yaml:"leaderElectionEnabled"`
	ResyncIAMPermissions  bool `env:"RESYNC_IAM_PERMISSIONS" yaml:"resyncIAMPermissions"`

	Aiven  Aiven  `yaml:"aiven"`
	Tenant Tenant `yaml:"tenant"`
	CNPG   CNPG   `yaml:"cnpg"`
	Google Google `yaml:"google"`
}

type Google struct {
	// TODO: GoogleProjectID should be in here as well
	Location string `env:"GOOGLE_LOCATION" yaml:"location"`
}

type Aiven struct {
	Project                      string `env:"AIVEN_PROJECT, required" yaml:"project"`
	ProjectVPCID                 string `env:"AIVEN_PROJECT_VPC_ID, required" yaml:"projectVPCID"`
	MetricsDestinationEndpointID string `env:"AIVEN_METRICS_DESTINATION_ENDPOINT_ID, required" yaml:"metricsDestinationEndpointID"`
}

type Tenant struct {
	Name string `env:"TENANT_NAME, required" yaml:"name"`
}

type CNPG struct {
	// ImageCatalogName is the name of the ClusterImageCatalog for CNPG version selection.
	ImageCatalogName string `env:"CNPG_IMAGE_CATALOG_NAME, default=postgresql" yaml:"imageCatalogName"`
	// StorageClass is the storage class for CNPG persistent volumes.
	StorageClass string `env:"CNPG_STORAGE_CLASS" yaml:"storageClass"`
	// WalBucketPrefix is the prefix used for GCS buckets for barman-cloud WAL storage.
	WalBucketPrefix string `env:"CNPG_WAL_BUCKET_PREFIX" yaml:"walBucketPrefix"`
	// DrBucketPrefix is the prefix used for GCS buckets for standalone DR backups.
	DrBucketPrefix string `env:"CNPG_DR_BUCKET_PREFIX" yaml:"drBucketPrefix"`
	// DrReaderServiceAccountEmail is the optional Google Service Account email
	// (typically nais-api) granted read-only object access on team DR buckets so
	// it can read backup manifests and sign download URLs.
	DrReaderServiceAccountEmail string `env:"CNPG_DR_READER_SERVICE_ACCOUNT_EMAIL" yaml:"drReaderServiceAccountEmail"`
	// BackupWorkerImage is the container image used for standalone backup copy and cleanup Jobs.
	BackupWorkerImage string `env:"CNPG_BACKUP_WORKER_IMAGE, default=europe-north1-docker.pkg.dev/nais-io/nais/images/pgrator:latest" yaml:"backupWorkerImage"`
	// BackupCopyDeadline bounds the whole standalone backup copy Job, including retries.
	BackupCopyDeadline time.Duration `env:"CNPG_BACKUP_COPY_DEADLINE, default=24h" yaml:"backupCopyDeadline"`
}

func NewConfig(ctx context.Context, lookuper envconfig.Lookuper) (*Config, error) {
	cfg := &Config{}
	err := envconfig.ProcessWith(ctx, &envconfig.Config{
		Target:   cfg,
		Lookuper: lookuper,
	})
	if err != nil {
		return nil, err
	}

	if err = validateWalBucketPrefixLength(cfg); err != nil {
		return nil, err
	}
	if cfg.CNPG.BackupCopyDeadline < time.Second {
		return nil, fmt.Errorf("CNPG_BACKUP_COPY_DEADLINE must be at least one second")
	}
	cfg.CNPG.DrReaderServiceAccountEmail = strings.TrimSpace(cfg.CNPG.DrReaderServiceAccountEmail)
	if email := cfg.CNPG.DrReaderServiceAccountEmail; email != "" && (!strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n")) {
		return nil, fmt.Errorf("CNPG_DR_READER_SERVICE_ACCOUNT_EMAIL %q must be a valid service account email", email)
	}

	return cfg, nil
}

// validateWalBucketPrefixLength makes sure that the configured prefix is not too long
// The prefix is combined with the UID from the postgres object to create the name of the WAL bucket.
// The WAL bucket name has a max length of 63 characters (DNS1035LabelMaxLength).
// See controller.physicalRenderer.bucketName
func validateWalBucketPrefixLength(cfg *Config) error {
	allowedPrefixLength := validation.DNS1035LabelMaxLength - uidLength
	prefixLength := len(cfg.CNPG.WalBucketPrefix)
	if prefixLength > allowedPrefixLength {
		return fmt.Errorf("WAL bucket prefix too long (%d), must be shorter than %d", prefixLength, allowedPrefixLength)
	}
	return nil
}

func (f *Config) Log(logger logr.Logger) {
	val := reflect.ValueOf(*f)
	typeOfStruct := val.Type()

	for i := 0; i < val.NumField(); i++ {
		logger.Info(fmt.Sprintf("%s: %v", typeOfStruct.Field(i).Name, val.Field(i).Interface()))
	}
}
