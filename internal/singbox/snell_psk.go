package singbox

import (
	"context"
	"errors"
	"regexp"

	"github.com/litebox/litebox/internal/singbox/snellprofile"
)

// SnellPSKOptions 仅用于创建和轮换。不会写回入口元数据或审计记录。
type SnellPSKOptions struct {
	Profile string `json:"snell_psk_profile,omitempty"`
	Custom  string `json:"snell_psk,omitempty"`
}

// 兼容旧的 43 位随机 PSK，限制手填字符集以便在各类订阅中原样下发。
var pskFormat = regexp.MustCompile(`^[A-Za-z0-9_-]{12,255}$`)

func ValidateSnellPSK(key string) error {
	if !pskFormat.MatchString(key) {
		return errors.New("Snell PSK 须为 12 至 255 位字母、数字、下划线或短横线")
	}
	return nil
}

// GenerateSnellPSK 接收已归一化的版本和整形模式。其他协议的预留 PSK 也走普通随机。
func GenerateSnellPSK(ctx context.Context, version int, mode string, o SnellPSKOptions) (string, error) {
	if version != SnellVersion6 || mode != string(SnellV6Default) {
		if o != (SnellPSKOptions{}) {
			return "", errors.New("只有 Snell v6 default 支持选择 PSK 策略")
		}
		return GenerateSnellKey()
	}
	if o.Profile != "custom" && o.Custom != "" {
		return "", errors.New("手填 PSK 需要选择自定义策略")
	}
	switch o.Profile {
	case "", "ascii", "popcount":
		return snellprofile.Generate(ctx, o.Profile != "popcount")
	case "random":
		return GenerateSnellKey()
	case "custom":
		if err := ValidateSnellPSK(o.Custom); err != nil {
			return "", err
		}
		return o.Custom, nil
	default:
		return "", errors.New("未知的 Snell PSK 策略")
	}
}
