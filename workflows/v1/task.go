package workflows

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
)

// TaskIdentifier is the struct that defines the unique identifier of a task.
// It is used to uniquely identify a task and specify its version.
type TaskIdentifier interface {
	Name() string
	Version() string
	Display() string
}

type taskIdentifier struct {
	name    string
	version string
}

var _ TaskIdentifier = &taskIdentifier{}

// NewTaskIdentifier creates a TaskIdentifier with the given name and version.
//
// Parameters:
//   - name: Non-empty task name (at most 256 bytes).
//   - version: Semantic version string in "v<major>.<minor>" format (such as "v1.0").
func NewTaskIdentifier(name, version string) TaskIdentifier {
	return taskIdentifier{
		name:    name,
		version: version,
	}
}

// Name returns the name of the task.
func (t taskIdentifier) Name() string {
	return t.name
}

// Version returns the version of the task.
func (t taskIdentifier) Version() string {
	return t.version
}

// Display returns a human-readable string representation of the task identifier, to be used in graph visualizations.
// Can be overridden during task execution to provide a more descriptive name.
func (t taskIdentifier) Display() string {
	return t.name
}

func (t taskIdentifier) String() string {
	return fmt.Sprintf("%s@%s", t.name, t.version)
}

// Task represents a submittable task payload: any JSON-serializable struct or proto.Message.
// It may optionally implement ExplicitlyIdentifiableTask and ExecutableTask.
type Task any

// ExplicitlyIdentifiableTask provides an explicit name and version for a task instead of deriving them from its Go struct name and version "v0.0".
type ExplicitlyIdentifiableTask interface {
	// Identifier returns the task's name, version, and default display label.
	Identifier() TaskIdentifier
}

// ExecutableTask is implemented by tasks that can be registered with and executed by a TaskRunner.
type ExecutableTask interface {
	// Execute runs the task with a task execution context supporting SubmitSubtask, Progress, GetTaskInfo, TaskDisplay, SetTaskDisplay, GetCurrentCluster, Datasets, Storage, Jobs, cache.Default, and cache.Named.
	// Returning a non-nil error marks the task as failed and consumes a retry unless it wraps ErrTaskInterrupted.
	Execute(ctx context.Context) error
}

func identifierFromTask(task Task) TaskIdentifier {
	if identifiableTask, ok := task.(ExplicitlyIdentifiableTask); ok {
		return identifiableTask.Identifier()
	}
	return &taskIdentifier{
		name:    getStructName(task),
		version: "v0.0", // default version
	}
}

// ValidateIdentifier performs client-side validation on a task identifier.
func ValidateIdentifier(identifier TaskIdentifier) error {
	if identifier.Name() == "" {
		return errors.New("task name is empty")
	}
	if len(identifier.Name()) > 256 {
		return errors.New("task name is too long")
	}
	_, _, err := parseVersion(identifier.Version())
	if err != nil {
		return err
	}
	return nil
}

var versionPattern = regexp.MustCompile(`^v(\d+)\.(\d+)$`)

// parseVersion parses the major and minor version from a string in the format "vMajor.Minor" and returns them as int64.
// If the version string is not in the correct format, an error is returned. It uses a regular expression to parse the version.
func parseVersion(version string) (int64, int64, error) {
	match := versionPattern.FindStringSubmatch(version)
	if len(match) != 3 { // first the whole match, then the two submatches (major and minor version)
		return 0, 0, fmt.Errorf("invalid task version: %s. expected format v<major>.<minor>, e.g. v3.2", version)
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid major version: %s", match[1])
	}
	minor, err := strconv.Atoi(match[2])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid minor version: %s", match[1])
	}
	return int64(major), int64(minor), nil
}

// getStructName returns the struct name of a task. If the task is a pointer, the name of the pointed-to type is returned.
// This function is used to generate a default identifier name for a task if it doesn't provide an explicit identifier.
func getStructName(task any) string {
	t := reflect.TypeOf(task)
	if t.Kind() == reflect.Pointer {
		return t.Elem().Name()
	}
	return t.Name()
}
