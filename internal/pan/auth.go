package pan

import (
	"context"
	"fmt"
	"net/url"
	"time"
)

// Token 是 OAuth 令牌。
type Token struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int64 // 秒
}

// UserInfo 是百度账号信息。
type UserInfo struct {
	UK        string
	Name      string
	AvatarURL string
}

// AuthorizeURL 生成授权页地址。
func (c *Client) AuthorizeURL(state, redirectURI string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.appKey)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", "basic,netdisk")
	q.Set("state", state)
	return c.oauthBase + "/oauth/2.0/authorize?" + q.Encode()
}

type tokenResp struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (c *Client) tokenRequest(ctx context.Context, form url.Values) (*Token, error) {
	var tr tokenResp
	if err := c.postForm(ctx, c.oauthBase+"/oauth/2.0/token", form, &tr); err != nil {
		return nil, err
	}
	if tr.Error != "" {
		return nil, &APIError{Errno: -6, Msg: tr.Error + ": " + tr.ErrorDescription, Op: "token"}
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("pan: token response missing access_token")
	}
	if tr.ExpiresIn == 0 {
		tr.ExpiresIn = 30 * 24 * 3600
	}
	return &Token{AccessToken: tr.AccessToken, RefreshToken: tr.RefreshToken, ExpiresIn: tr.ExpiresIn}, nil
}

// ExchangeCode 用授权码换取令牌。
func (c *Client) ExchangeCode(ctx context.Context, code, redirectURI string) (*Token, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("client_id", c.appKey)
	form.Set("client_secret", c.secretKey)
	form.Set("redirect_uri", redirectURI)
	return c.tokenRequest(ctx, form)
}

// Refresh 刷新令牌。
func (c *Client) Refresh(ctx context.Context, refreshToken string) (*Token, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", c.appKey)
	form.Set("client_secret", c.secretKey)
	return c.tokenRequest(ctx, form)
}

// UInfo 获取用户信息（uk 是网盘目录命名依据）。
func (c *Client) UInfo(ctx context.Context, accessToken string) (*UserInfo, error) {
	q := url.Values{}
	q.Set("method", "uinfo")
	q.Set("access_token", accessToken)
	var out struct {
		BaiduName   string `json:"baidu_name"`
		NetdiskName string `json:"netdisk_name"`
		UK          any    `json:"uk"`
		AvatarURL   string `json:"avatar_url"`
	}
	if err := c.getJSON(ctx, c.panBase+"/rest/2.0/xpan/nas?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	name := out.NetdiskName
	if name == "" {
		name = out.BaiduName
	}
	return &UserInfo{UK: anyToStr(out.UK), Name: name, AvatarURL: out.AvatarURL}, nil
}

func anyToStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return fmt.Sprintf("%.0f", t)
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", t)
	}
}

// TokenExpiry 便于调用方计算过期时间。
func TokenExpiry(t *Token, now time.Time) int64 {
	return now.Add(time.Duration(t.ExpiresIn) * time.Second).Unix()
}
