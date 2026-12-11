package catalog

// Package declares the components and typed inputs of a catalog entry.
type Package struct {
	SchemaVersion int            `toml:"schema_version" json:"schema_version"`
	ID            string         `toml:"id" json:"id"`
	Name          string         `toml:"name" json:"name"`
	Instances     *Instances     `toml:"instances" json:"instances,omitempty"`
	Instance      *InputSection  `toml:"instance" json:"instance,omitempty"`
	Target        *TargetInputs  `toml:"target" json:"target,omitempty"`
	Targets       *TargetRules   `toml:"targets" json:"targets,omitempty"`
	Dir           string         `toml:"-" json:"dir"`
	Skill         *Skill         `toml:"skill" json:"skill"`
	Skills        []Skill        `toml:"skills" json:"skills,omitempty"`
	Plugins       []Plugin       `toml:"plugins" json:"plugins,omitempty"`
	Sets          []ComponentSet `toml:"-" json:"sets,omitempty"`
	ManifestID    string         `toml:"-" json:"manifest_id,omitempty"`
	MCP           *MCP           `toml:"mcp" json:"mcp"`
	MCPs          []MCP          `toml:"mcps" json:"mcps"`
	UI            *Presentation  `toml:"ui" json:"ui"`
	Inputs        []Input        `toml:"inputs" json:"inputs"`
	Shared        *SharedInputs  `toml:"shared" json:"shared,omitempty"`
	Templates     []Template     `toml:"templates" json:"templates"`
	Generator     *Command       `toml:"generator" json:"generator"`
	RawManifest   map[string]any `toml:"-" json:"-"`
}

type Instances struct {
	Mapping string `toml:"mapping" json:"mapping"`
}

type TargetRules struct {
	ReservedNames []string `toml:"reserved_names" json:"reserved_names,omitempty"`
}

// TargetNameReserved reports a reservation declared by this Capability.
func (p Package) TargetNameReserved(name string) bool {
	if p.Targets == nil {
		return false
	}
	for _, reserved := range p.Targets.ReservedNames {
		if name == reserved {
			return true
		}
	}
	return false
}

type SharedInputs struct {
	Inputs []Input `toml:"inputs" json:"inputs"`
}

type InputSection struct {
	Inputs []Input `toml:"inputs" json:"inputs"`
}

type TargetInputs struct {
	Inputs []Input       `toml:"inputs" json:"inputs"`
	Shared *SharedInputs `toml:"shared" json:"shared,omitempty"`
}

// InstanceMapping is one-to-one for capabilities without an explicit mapping.
func (p Package) InstanceMapping() string {
	if p.Instances == nil || p.Instances.Mapping == "" {
		return "per-target"
	}
	return p.Instances.Mapping
}

func (p Package) MCPDefinitions() []MCP {
	return p.MCPProfiles()
}

func (p Package) HasMCP() bool { return len(p.MCPProfiles()) > 0 }

// MCPProfiles returns every declared MCP in declaration order while retaining
// compatibility with the original single [mcp] manifest form.
func (p Package) MCPProfiles() []MCP {
	profiles := make([]MCP, 0, len(p.MCPs)+1)
	if p.MCP != nil {
		profiles = append(profiles, *p.MCP)
	}
	profiles = append(profiles, p.MCPs...)
	return profiles
}

type Presentation struct {
	Sections []Section  `toml:"sections" json:"sections"`
	Actions  []UIAction `toml:"actions" json:"actions,omitempty"`
	Tables   []UITable  `toml:"tables" json:"tables,omitempty"`
}
type Section struct {
	ID      string   `toml:"id" json:"id"`
	Title   string   `toml:"title" json:"title"`
	Fields  []string `toml:"fields" json:"fields"`
	Tables  []string `toml:"tables" json:"tables,omitempty"`
	Actions []string `toml:"actions" json:"actions,omitempty"`
}
type UIAction struct {
	ID              string `toml:"id" json:"id"`
	Label           string `toml:"label" json:"label"`
	Type            string `toml:"type" json:"type"`
	Skill           string `toml:"skill" json:"skill,omitempty"`
	PublishSkill    bool   `toml:"publish_skill" json:"publish_skill,omitempty"`
	GeneratorResult string `toml:"generator_result" json:"generator_result,omitempty"`
}
type UITable struct {
	ID       string          `toml:"id" json:"id"`
	RowsFrom string          `toml:"rows_from" json:"rows_from"`
	RowKey   []string        `toml:"row_key" json:"row_key"`
	Columns  []UITableColumn `toml:"columns" json:"columns"`
}
type UITableColumn struct {
	Field    string `toml:"field" json:"field"`
	Label    string `toml:"label" json:"label"`
	Editable bool   `toml:"editable" json:"editable"`
	Type     string `toml:"type" json:"type,omitempty"`
}
type Skill struct {
	Name      string     `toml:"name" json:"name"`
	Source    string     `toml:"source" json:"source"`
	Files     []string   `toml:"files" json:"files"`
	Templates []Template `toml:"templates" json:"templates,omitempty"`
	Generator *Command   `toml:"generator" json:"generator,omitempty"`
}
type Plugin struct {
	Name         string `toml:"name" json:"name"`
	Format       string `toml:"format" json:"format"`
	Source       string `toml:"source" json:"source"`
	EnabledInput string `toml:"enabled_input" json:"enabled_input,omitempty"`
}
type Input struct {
	Name           string         `toml:"name" json:"name"`
	Scope          string         `toml:"-" json:"scope,omitempty"`
	VaultPath      string         `toml:"vault_path" json:"vault_path,omitempty"`
	Shared         bool           `toml:"-" json:"shared,omitempty"`
	Regex          string         `toml:"regex" json:"regex,omitempty"`
	ConfigKey      string         `toml:"config_key" json:"config_key"`
	ExclusiveGroup string         `toml:"exclusive_group" json:"exclusive_group"`
	Type           string         `toml:"type" json:"type"`
	Label          string         `toml:"label" json:"label"`
	Hint           string         `toml:"hint" json:"hint"`
	Required       bool           `toml:"required" json:"required"`
	AuthRequired   bool           `toml:"auth_required" json:"auth_required,omitempty"`
	AuthPrompt     bool           `toml:"auth_prompt" json:"auth_prompt,omitempty"`
	Multiple       bool           `toml:"multiple" json:"multiple"`
	Default        any            `toml:"default" json:"default"`
	Min            *float64       `toml:"min" json:"min"`
	Max            *float64       `toml:"max" json:"max"`
	MinItems       *int           `toml:"min_items" json:"min_items"`
	MaxItems       *int           `toml:"max_items" json:"max_items"`
	Options        []Choice       `toml:"options" json:"options"`
	OptionsFrom    string         `toml:"options_from" json:"options_from"`
	VisibleWhen    map[string]any `toml:"visible_when" json:"visible_when"`

	// PrivateVaultFallback holds the Capability's original path when the Pack
	// overrides Vault storage. An empty path uses the normal private default.
	PrivateVaultFallback *string `toml:"-" json:"-"`
}
type Choice struct {
	Value          string `toml:"value" json:"value"`
	Label          string `toml:"label" json:"label"`
	DisabledReason string `toml:"disabled_reason,omitempty" json:"disabled_reason,omitempty"`
}
type Template struct {
	Source      string `toml:"source" json:"source"`
	Destination string `toml:"destination" json:"destination"`
}
type Command struct {
	Target         string   `toml:"target" json:"target,omitempty"`
	Argv           []string `toml:"command" json:"command"`
	Windows        *Command `toml:"windows" json:"windows"`
	TimeoutSeconds int      `toml:"timeout_seconds" json:"timeout_seconds"`
}
type ConditionalPort struct {
	ContainerPort      int            `toml:"container_port" json:"container_port"`
	ContainerPortInput string         `toml:"container_port_input" json:"container_port_input,omitempty"`
	HostPortInput      string         `toml:"host_port_input" json:"host_port_input"`
	When               map[string]any `toml:"when" json:"when"`
}
type MCP struct {
	SkillReaders          []SkillReader      `toml:"skill_readers" json:"skill_readers,omitempty"`
	BrowserController     *BrowserController `toml:"browser_controller" json:"browser_controller,omitempty"`
	CredentialFiles       []string           `toml:"credential_files" json:"credential_files,omitempty"`
	Name                  string             `toml:"name" json:"name"`
	EnabledInput          string             `toml:"enabled_input" json:"enabled_input,omitempty"`
	RegistrationNameInput string             `toml:"registration_name_input" json:"registration_name_input,omitempty"`
	TokenInput            string             `toml:"token_input" json:"token_input,omitempty"`
	TokenFileInput        string             `toml:"token_file_input" json:"token_file_input,omitempty"`
	TokenEnvInput         string             `toml:"token_env_input" json:"token_env_input,omitempty"`
	TokenHeader           string             `toml:"token_header" json:"token_header,omitempty"`
	TokenPrefix           string             `toml:"token_prefix" json:"token_prefix,omitempty"`
	TokenAuthModeInput    string             `toml:"token_auth_mode_input" json:"token_auth_mode_input,omitempty"`
	TokenUsernameInput    string             `toml:"token_username_input" json:"token_username_input,omitempty"`
	TokenContainerEnv     string             `toml:"token_container_env" json:"token_container_env,omitempty"`
	Args                  []string           `toml:"args" json:"args,omitempty"`
	Env                   map[string]string  `toml:"env" json:"env,omitempty"`
	EnvInputs             map[string]string  `toml:"env_inputs" json:"env_inputs,omitempty"`
	SecretEnvInputs       map[string]string  `toml:"secret_env_inputs" json:"secret_env_inputs,omitempty"`
	VaultSecretEnvInputs  map[string]string  `toml:"vault_secret_env_inputs" json:"vault_secret_env_inputs,omitempty"`
	VaultAuthEnv          string             `toml:"vault_auth_env" json:"vault_auth_env,omitempty"`
	Runtime               string             `toml:"runtime" json:"runtime"`
	BuildContext          string             `toml:"build_context" json:"build_context"`
	Image                 string             `toml:"image" json:"image"`
	ReleaseImage          string             `toml:"release_image" json:"release_image,omitempty"`
	Transport             string             `toml:"transport" json:"transport"`
	ExternalURL           string             `toml:"external_url" json:"external_url,omitempty"`
	ContainerPort         int                `toml:"container_port" json:"container_port"`
	EndpointPath          string             `toml:"endpoint_path" json:"endpoint_path"`
	HealthPath            string             `toml:"health_path" json:"health_path,omitempty"`
	AuthenticateOnApply   *bool              `toml:"authenticate_on_apply" json:"authenticate_on_apply,omitempty"`
	HostPortInput         string             `toml:"host_port_input" json:"host_port_input"`
	BindIPInput           string             `toml:"bind_ip_input" json:"bind_ip_input,omitempty"`
	AdvertisedHostInput   string             `toml:"advertised_host_input" json:"advertised_host_input,omitempty"`
	RegistrationTimeoutMS int                `toml:"registration_timeout_ms" json:"registration_timeout_ms"`
	Actions               map[string]Command `toml:"actions" json:"actions"`
	AdditionalPorts       []ConditionalPort  `toml:"additional_ports" json:"additional_ports,omitempty"`
}

type SkillReader struct {
	Capability  string `toml:"capability" json:"capability"`
	Skill       string `toml:"skill" json:"skill"`
	Destination string `toml:"destination" json:"destination"`
}

type BrowserController struct {
	When                    map[string]any `toml:"when" json:"when,omitempty"`
	AdapterPath             string         `toml:"adapter_path" json:"adapter_path,omitempty"`
	ProfileVolumeInput      string         `toml:"profile_volume_input" json:"profile_volume_input"`
	AccessConfigInput       string         `toml:"access_config_input" json:"access_config_input,omitempty"`
	StartupURL              string         `toml:"startup_url" json:"startup_url,omitempty"`
	DefaultPopupAllowedURLs []string       `toml:"default_popup_allowed_urls" json:"default_popup_allowed_urls,omitempty"`
}

// ShouldAuthenticateOnApply preserves the historical behavior when the
// manifest field is omitted while allowing a capability to require explicit Login.
func (m MCP) ShouldAuthenticateOnApply() bool {
	return m.AuthenticateOnApply == nil || *m.AuthenticateOnApply
}
