package perfuncted

// ReleaseHeldInput releases input the session is holding. It leaves the
// authorized backend open so the same session can continue sending input.
func (h InputBundle) ReleaseHeldInput() (err error) {
	ctx, op, err := h.operationScope().begin(scopeShort, 0)
	if err != nil {
		return err
	}
	defer op.Finish(&err)
	return h.handle.ReleaseHeldInput(ctx)
}
