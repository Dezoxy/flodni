package nntppool

// findGroup searches mainGroups and backupGroups by name.
func (c *Client) findGroup(name string) *providerGroup {
	for _, gs := range []*[]*providerGroup{c.mainGroups.Load(), c.backupGroups.Load()} {
		for _, g := range *gs {
			if g.name == name {
				return g
			}
		}
	}
	return nil
}
