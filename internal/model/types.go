// Package model defines domain types for ClashGraph's multi-language symbol extraction,
// cross-branch semantic collision detection, and safe merge-order planning.
package model

// Severity ranks the risk of a cross-PR collision.
type Severity string

const (
	SeverityCritical Severity = "CRITICAL"
	SeverityHigh     Severity = "HIGH"
	SeverityMedium   Severity = "MEDIUM"
)

// CollisionKind classifies the exact type of semantic conflict between two branches.
type CollisionKind string

const (
	KindSignatureClash    CollisionKind = "SIGNATURE_CLASH"
	KindRemovedSymbol     CollisionKind = "REMOVED_SYMBOL"
	KindContractDrift     CollisionKind = "CONTRACT_DRIFT"
	KindEnvVarRemoved     CollisionKind = "ENV_VAR_REMOVED"
	KindBehavioralHotzone CollisionKind = "BEHAVIORAL_HOTZONE"
	KindTransitiveClash   CollisionKind = "TRANSITIVE_CLASH"
	KindTextConflict      CollisionKind = "TEXT_CONFLICT"
)

// FuncSig describes a function or method definition extracted from a source file.
type FuncSig struct {
	Name        string   `json:"name"`
	File        string   `json:"file"`
	Line        int      `json:"line"`
	Language    string   `json:"language,omitempty"`
	Package     string   `json:"package,omitempty"`
	Receiver    string   `json:"receiver,omitempty"`
	MinArgs     int      `json:"min_args"`
	MaxArgs     int      `json:"max_args"` // -1 means variadic
	Params      []string `json:"params"`
	Exported    bool     `json:"exported"`
	BodyHash    string   `json:"body_hash"`
	SignatureRe string   `json:"signature"`
	Calls       []string `json:"calls,omitempty"`
}

// TypeDef describes a struct, interface, class, or dataclass and its fields.
type TypeDef struct {
	Name     string   `json:"name"`
	File     string   `json:"file"`
	Line     int      `json:"line"`
	Language string   `json:"language,omitempty"`
	Package  string   `json:"package,omitempty"`
	Fields   []string `json:"fields"`
}

// CallSite records a function/method invocation with its observed argument count and scoping context.
type CallSite struct {
	Name            string   `json:"name"`
	File            string   `json:"file"`
	Line            int      `json:"line"`
	Language        string   `json:"language,omitempty"`
	Package         string   `json:"package,omitempty"`
	Qualifier       string   `json:"qualifier,omitempty"`
	ReceiverType    string   `json:"receiver_type,omitempty"`
	ModuleImports   []string `json:"module_imports,omitempty"`
	ImportedSymbols []string `json:"imported_symbols,omitempty"`
	ArgCount        int      `json:"arg_count"`
}

// FieldAccess records a property/field read or write (e.g. `user.legacyTier`) with receiver/scope info.
type FieldAccess struct {
	Field           string   `json:"field"`
	File            string   `json:"file"`
	Line            int      `json:"line"`
	Language        string   `json:"language,omitempty"`
	Package         string   `json:"package,omitempty"`
	Receiver        string   `json:"receiver,omitempty"`
	ReceiverType    string   `json:"receiver_type,omitempty"`
	ModuleImports   []string `json:"module_imports,omitempty"`
	ImportedSymbols []string `json:"imported_symbols,omitempty"`
}

// EnvRef records an environment variable reference (e.g. `os.Getenv("STRIPE_KEY")`).
type EnvRef struct {
	Name string `json:"name"`
	File string `json:"file"`
	Line int    `json:"line"`
}

// FileFacts holds all semantic facts extracted from a single file snapshot.
type FileFacts struct {
	Path          string        `json:"path"`
	Language      string        `json:"language"`
	Package       string        `json:"package,omitempty"`
	Functions     []FuncSig     `json:"functions"`
	Types         []TypeDef     `json:"types"`
	Calls         []CallSite    `json:"calls"`
	FieldReads    []FieldAccess `json:"field_reads"`
	EnvVars       []EnvRef      `json:"env_vars"`
	Imports       []string      `json:"imports"`
	ModuleImports []string      `json:"module_imports,omitempty"`
}

// SigChange captures a breaking or notable function signature change within one branch.
type SigChange struct {
	Name     string  `json:"name"`
	File     string  `json:"file"`
	Language string  `json:"language,omitempty"`
	Package  string  `json:"package,omitempty"`
	Receiver string  `json:"receiver,omitempty"`
	Before   FuncSig `json:"before"`
	After    FuncSig `json:"after"`
}

// FieldRemoval captures a field removed from a type/interface/struct in one branch.
type FieldRemoval struct {
	TypeName string `json:"type_name"`
	Field    string `json:"field"`
	File     string `json:"file"`
	Language string `json:"language,omitempty"`
	Package  string `json:"package,omitempty"`
}

// BranchDelta summarizes all semantic changes introduced by a branch relative to its merge-base.
type BranchDelta struct {
	Branch        string         `json:"branch"`
	MergeBase     string         `json:"merge_base"`
	ChangedFiles  []string       `json:"changed_files"`
	RemovedFuncs  []FuncSig      `json:"removed_funcs"`
	ChangedSigs   []SigChange    `json:"changed_sigs"`
	ModifiedFuncs []FuncSig      `json:"modified_funcs"`
	RemovedFields []FieldRemoval `json:"removed_fields"`
	RemovedEnv    []EnvRef       `json:"removed_env"`
	AddedCalls    []CallSite     `json:"added_calls"`
	AddedFields   []FieldAccess  `json:"added_fields"`
	AddedEnv      []EnvRef       `json:"added_env"`
	AddedImports  []string       `json:"added_imports"`
}

// Collision represents one concrete semantic (or text) conflict between two open branches.
type Collision struct {
	ID             string        `json:"id"`
	Severity       Severity      `json:"severity"`
	Kind           CollisionKind `json:"kind"`
	ProviderBranch string        `json:"provider_branch"` // branch making the breaking/upstream change
	ConsumerBranch string        `json:"consumer_branch"` // branch newly depending on old contract
	Symbol         string        `json:"symbol"`
	ProviderFile   string        `json:"provider_file"`
	ConsumerFile   string        `json:"consumer_file"`
	ConsumerLine   int           `json:"consumer_line,omitempty"`
	Summary        string        `json:"summary"`
	Detail         string        `json:"detail"`
	Recommendation string        `json:"recommendation"`
	GitCleanMerge  bool          `json:"git_clean_merge"`
}

// MergeWave groups branches that can safely merge in parallel in a given wave.
type MergeWave struct {
	Wave     int      `json:"wave"`
	Branches []string `json:"branches"`
	Note     string   `json:"note"`
}

// AnalysisReport is the complete output of scanning a Git repository's open branches.
type AnalysisReport struct {
	RepoPath       string        `json:"repo_path"`
	BaseBranch     string        `json:"base_branch"`
	Branches       []BranchDelta `json:"branches"`
	Collisions     []Collision   `json:"collisions"`
	MergePlan      []MergeWave   `json:"merge_plan"`
	CriticalCount  int           `json:"critical_count"`
	HighCount      int           `json:"high_count"`
	MediumCount    int           `json:"medium_count"`
	CleanGitHidden int           `json:"clean_git_hidden"` // semantic clashes where Git reports 0 merge conflicts!
}
