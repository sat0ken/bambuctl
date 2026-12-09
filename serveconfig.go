package main

import "time"

// The serve section is read in every build, so a config file written for
// a server does not fail in a build without serve.

// serveConfig is the serve section of the config file.
type serveConfig struct {
	Listen         string        `yaml:"listen"`
	BaseURL        string        `yaml:"base_url"`
	DataDir        string        `yaml:"data_dir"`
	PollInterval   time.Duration `yaml:"poll_interval"`
	MaxJobsPerSync int           `yaml:"max_jobs_per_sync"`
	BedMode        string        `yaml:"bed_mode"`
	Auth           authConfig    `yaml:"auth"`
	Discord        discordConfig `yaml:"discord"`
}

type authConfig struct {
	AllowedUsers []string `yaml:"allowed_users"`
}

type discordConfig struct {
	ChannelID      string   `yaml:"channel_id"`
	AllowedUserIDs []string `yaml:"allowed_user_ids"`
	Mention        string   `yaml:"mention"`
}
