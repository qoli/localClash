package runtimeprofile

import "gopkg.in/yaml.v3"

func readDNSPolicyOrder(data []byte, root ...string) ([]string, error) {
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return nil, err
	}
	policy := yamlMappingValue(&node, append(root, "dns", "nameserver-policy")...)
	var order []string
	if policy != nil {
		for i := 0; i < len(policy.Content); i += 2 {
			order = append(order, policy.Content[i].Value)
		}
	}
	return order, nil
}

// MarshalConfig preserves the profile's DNS policy priority. Mihomo uses the
// first matching policy, so alphabetically sorting its keys can change routing.
func MarshalConfig(profile Profile, config map[string]any) ([]byte, error) {
	var node yaml.Node
	if err := node.Encode(config); err != nil {
		return nil, err
	}
	if policy := yamlMappingValue(&node, "dns", "nameserver-policy"); policy != nil {
		original := policy.Content
		pairs := make(map[string][]*yaml.Node, len(original)/2)
		for i := 0; i < len(original); i += 2 {
			pairs[original[i].Value] = original[i : i+2]
		}
		policy.Content = nil
		for _, key := range profile.dnsPolicyOrder {
			policy.Content = append(policy.Content, pairs[key]...)
			delete(pairs, key)
		}
		for i := 0; i < len(original); i += 2 {
			policy.Content = append(policy.Content, pairs[original[i].Value]...)
		}
	}
	return yaml.Marshal(&node)
}

func yamlMappingValue(node *yaml.Node, path ...string) *yaml.Node {
	if node.Kind == yaml.DocumentNode {
		node = node.Content[0]
	}
	for _, key := range path {
		var child *yaml.Node
		if node.Kind == yaml.MappingNode {
			for i := 0; i < len(node.Content); i += 2 {
				if node.Content[i].Value == key {
					child = node.Content[i+1]
					break
				}
			}
		}
		if child == nil {
			return nil
		}
		node = child
	}
	if node.Kind != yaml.MappingNode {
		return nil
	}
	return node
}
