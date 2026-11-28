package expr_test

import (
	"fmt"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
)

func ExampleEnv_Condition() {
	env, err := expr.NewEnv(expr.Vars{"subject", "run", "check"})
	if err != nil {
		panic(err)
	}
	ready, err := env.Condition("check.status == 'done' && check.replicas >= 3")
	if err != nil {
		panic(err)
	}

	// Values come from JSON: replicas is a double.
	holds, err := ready.Holds(map[string]any{
		"check": map[string]any{"status": "done", "replicas": float64(3)},
	})
	fmt.Println(holds, err)

	// Before the step has answered, check is null and the condition is
	// unknown.
	holds, err = ready.Holds(nil)
	fmt.Println(holds, err)
	// Output:
	// true <nil>
	// false condition "check.status == 'done' && check.replicas >= 3": no such key: status
}

func ExampleEnv_Template() {
	env, err := expr.NewEnv(expr.Vars{"subject", "run"})
	if err != nil {
		panic(err)
	}
	// size comes from JSON, so it is a double: arithmetic with it takes
	// doubles (2.0) or converts it (int(subject.size)).
	args, err := env.Template(map[string]any{
		"cluster":  "${ subject.name }",
		"replicas": "${ int(subject.size) * 2 }",
		"reason":   "scale ${ subject.name } to ${ subject.size * 2.0 }",
		"literal":  "$${ kept }",
	})
	if err != nil {
		panic(err)
	}
	out, err := args.Render(map[string]any{
		"subject": map[string]any{"name": "alpha", "size": float64(2)},
	})
	fmt.Println(out, err)
	// Output:
	// map[cluster:alpha literal:${ kept } reason:scale alpha to 4 replicas:4] <nil>
}
