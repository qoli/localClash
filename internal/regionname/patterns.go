// Package regionname defines subscription-name hints, never measured exit geography.
package regionname

// Patterns follow Aethersailor's six regional selectors at:
// https://github.com/Aethersailor/Custom_OpenClash_Rules/blob/ca6a3fa9a9226bb9b42330c3cac06f6bd4fbbd1a/cfg/Custom_Clash.ini#L107-L112
//
// Preserve the source aliases and case sensitivity without adding local aliases
// or case folding.
// The source subconverter uses PCRE2 UTF without UCP: its \b and \d are ASCII.
// Explicit ASCII word contexts and digits preserve that behavior in both Go's
// regexp and Mihomo Smart's Unicode-aware regexp2 engine.
// Japan's (?<!尼|-)日 is written as (^|[^尼-])日 for Go regexp. Only boolean
// matching is used, so consuming the preceding rune preserves its meaning.
const (
	HongKong     = `(🇭🇰|港|(^|[^A-Za-z0-9_])HK(?:[-_ ]?[0-9]+(?:[-_ ]?[A-Za-z]{2,})?)?([^A-Za-z0-9_]|$)|hk|Hong Kong|Hongkong|Hong kong|HongKong|hongkong|HONG KONG|HONGKONG|深港|HKG|九龙|Kowloon|新界|沙田|荃湾|葵涌)`
	UnitedStates = `(🇺🇸|美|波特兰|达拉斯|俄勒冈|凤凰城|费利蒙|硅谷|拉斯维加斯|洛杉矶|圣何塞|圣克拉拉|西雅图|芝加哥|纽约|纽纽|亚特兰大|迈阿密|华盛顿|(^|[^A-Za-z0-9_])US(?:[-_ ]?[0-9]+(?:[-_ ]?[A-Za-z]{2,})?)?([^A-Za-z0-9_]|$)|United States|UnitedStates|UNITED STATES|USA|America|AMERICA|JFK|EWR|IAD|ATL|ORD|MIA|NYC|LAX|SFO|SEA|DFW|SJC)`
	Japan        = `(🇯🇵|日本|川日|东京|大阪|泉日|埼玉|沪日|深日|(^|[^尼-])日|(^|[^A-Za-z0-9_])JP(?:[-_ ]?[0-9]+(?:[-_ ]?[A-Za-z]{2,})?)?([^A-Za-z0-9_]|$)|Japan|JAPAN|JPN|NRT|HND|KIX|TYO|OSA|关西|Kansai|KANSAI)`
	Singapore    = `(🇸🇬|新加坡|坡|狮城|(^|[^A-Za-z0-9_])SG(?:[-_ ]?[0-9]+(?:[-_ ]?[A-Za-z]{2,})?)?([^A-Za-z0-9_]|$)|Singapore|SINGAPORE|SIN)`
	Taiwan       = `(🇹🇼|🇼🇸|台|新北|彰化|(^|[^A-Za-z0-9_])TW(?:[-_ ]?[0-9]+(?:[-_ ]?[A-Za-z]{2,})?)?([^A-Za-z0-9_]|$)|Taiwan|TAIWAN|TWN|TPE|ROC)`
	Korea        = `(🇰🇷|(^|[^A-Za-z0-9_])KR(?:[-_ ]?[0-9]+(?:[-_ ]?[A-Za-z]{2,})?)?([^A-Za-z0-9_]|$)|Korea|KOREA|KOR|首尔|韩|韓|春川|Chuncheon|ICN)`
)
