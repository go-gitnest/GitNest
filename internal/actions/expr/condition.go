package expr

// StepEnabled evaluates a step's if expression with the implicit success()
// condition used when the expression has no explicit status check.
func StepEnabled(source string, ctx Context) (bool, error) {
	if source == "" {
		return !ctx.Failed && !ctx.Cancelled, nil
	}
	expression, err := Parse(source)
	if err != nil {
		return false, err
	}
	if (ctx.Failed || ctx.Cancelled) && !checksStatus(expression.root) {
		return false, nil
	}
	value, err := expression.Eval(ctx)
	return truthy(value), err
}

func checksStatus(n node) bool {
	switch n := n.(type) {
	case propertyNode:
		return checksStatus(n.base)
	case indexNode:
		return checksStatus(n.base) || checksStatus(n.index)
	case unaryNode:
		return checksStatus(n.value)
	case binaryNode:
		return checksStatus(n.left) || checksStatus(n.right)
	case callNode:
		switch n.name {
		case "success", "failure", "cancelled", "always":
			return true
		}
		for _, argument := range n.args {
			if checksStatus(argument) {
				return true
			}
		}
	}
	return false
}
