package typedef

import "errors"

type Repository struct {
	Name               string   `yaml:"name"`
	URL                string   `yaml:"url"`
	Cron               string   `yaml:"cron"`
	Storage            []string `yaml:"storage"`
	UseCache           bool     `yaml:"useCache"`
	Type               string   `yaml:"type"` // repo, user, org (default: repo)
	OrgName            string   `yaml:"orgName"`
	AllBranches        bool     `yaml:"allBranches"`              // pull all branches or not (default: false)
	Depth              int      `yaml:"depth"`                    // pull depth: 0, 1, ... (default: 0, means all commit logs)
	CloneBatchSize     int      `yaml:"cloneBatchSize,omitempty"` // 0 disables staged first code clone
	DownloadReleases   bool     `yaml:"downloadReleases"`         // download releases or not (default: false)
	DownloadIssues     bool     `yaml:"downloadIssues"`           // download issues or not (default: false)
	DownloadWiki       bool     `yaml:"downloadWiki"`             // download wiki or not (default: false)
	DownloadDiscussion bool     `yaml:"downloadDiscussion"`       // download discussion or not (default: false)
}

func (r Repository) ValidateCloneBatchSize() error {
	if r.CloneBatchSize < 0 {
		return errors.New("cloneBatchSize cannot be negative")
	}
	if r.CloneBatchSize > 0 && (!r.UseCache || r.Depth != 0) {
		return errors.New("cloneBatchSize requires useCache: true and depth: 0")
	}
	return nil
}

func (r *Repository) GetType() string {
	// backward compatibility, default to repo
	if r.Type == "" {
		return TypeRepo
	}
	return r.Type
}
