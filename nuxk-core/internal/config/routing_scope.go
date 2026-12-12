package config

import "errors"

type HorizonScope string

const (
	ScopeGlobal HorizonScope = "global"
	ScopePolicy HorizonScope = "policy"
)

var ErrHorizonScope = errors.New("Выберите «Весь трафик» или «По политикам».")

func (s HorizonScope) Valid() bool {
	return s == ScopeGlobal || s == ScopePolicy
}

func SaveHorizonScope(path string, scope HorizonScope) error {
	if !scope.Valid() {
		return ErrHorizonScope
	}
	return saveAssignments(path, assignment{"HORIZON_SCOPE", string(scope)})
}
