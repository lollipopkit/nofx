package nofxos

// ResolveClient returns a nofxos data client that talks directly to nofxos.ai
// with the built-in free auth key. The walletKey argument is accepted for
// backward compatibility and ignored — claw402/x402 payment routing was removed.
func ResolveClient(_ string) *Client {
	return NewClient(DefaultBaseURL, DefaultAuthKey)
}
