package web

import (
	"errors"
	"testing"

	"github.com/BZYA-Community/WebsiteCore/internal/core"
	"github.com/BZYA-Community/WebsiteCore/internal/core/ms"
	model "github.com/BZYA-Community/WebsiteCore/internal/model/web"
	"github.com/BZYA-Community/WebsiteCore/internal/servants/base"
	"gorm.io/gorm"
)

type failedFollowData struct {
	core.DataService
	err error
}

func (d failedFollowData) FollowUser(int64, int64) error { return d.err }

func TestFollowUserErrors(t *testing.T) {
	req := &model.FollowUserReq{UserId: 2}
	req.User = &ms.User{Model: &ms.Model{ID: 1}}
	for _, tc := range []struct{ err, want error }{
		{gorm.ErrRecordNotFound, model.ErrNoExistUsername},
		{errors.New("write failed"), model.ErrFolloUserFailed},
	} {
		s := newFollowshipSrv(&base.DaoServant{Ds: failedFollowData{err: tc.err}})
		if err := s.FollowUser(req); err != tc.want {
			t.Errorf("follow error %v returned %v, want %v", tc.err, err, tc.want)
		}
	}
}

func TestFollowNotificationIdentifiesSender(t *testing.T) {
	for _, tc := range []struct{ nickname, want string }{
		{nickname: "小明", want: "小明关注了你"},
		{want: "follower关注了你"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			user := &ms.User{Model: &ms.Model{ID: 12}, Username: "follower", Nickname: tc.nickname}
			message := followNotification(user, 34)
			if message.Brief != tc.want {
				t.Fatalf("notification preview = %q, want %q", message.Brief, tc.want)
			}
			if message.SenderUserID != 12 || message.ReceiverUserID != 34 || message.Type != ms.MsgTypeSystem {
				t.Fatalf("notification lost sender, recipient or system type: %+v", message)
			}
		})
	}
}
