// Copyright 2022 ROC. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package web

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/BZYA-Community/WebsiteCore/internal/conf"
	"github.com/BZYA-Community/WebsiteCore/internal/core"
	"github.com/BZYA-Community/WebsiteCore/internal/core/cs"
	"github.com/BZYA-Community/WebsiteCore/internal/core/ms"
	"github.com/BZYA-Community/WebsiteCore/internal/dao/cache"
	"github.com/BZYA-Community/WebsiteCore/internal/dao/jinzhu/dbr"
	"github.com/BZYA-Community/WebsiteCore/internal/model/joint"
	"github.com/BZYA-Community/WebsiteCore/internal/model/web"
	"github.com/BZYA-Community/WebsiteCore/internal/postcaptcha"
	"github.com/BZYA-Community/WebsiteCore/internal/servants/base"
	"github.com/BZYA-Community/WebsiteCore/internal/servants/chain"
	"github.com/BZYA-Community/WebsiteCore/pkg/xerror"
	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type coreSrv struct {
	*base.DaoServant
	oss            core.ObjectStorageService
	captcha        captchaVerifier
	security       *accountSecurity
	wc             core.WebCache
	messagesExpire int64
	prefixMessages string
}

func (s *coreSrv) Chain() gin.HandlersChain {
	return gin.HandlersChain{chain.JWT()}
}

func (s *coreSrv) SyncSearchIndex(req *web.SyncSearchIndexReq) error {
	if !req.User.HasPermission("site.manage") {
		return web.ErrNoPermission
	}
	s.PushAllPostToSearch()
	return nil
}

func (s *coreSrv) GetUserInfo(req *web.UserInfoReq) (*web.UserInfoResp, error) {
	user, err := s.Ds.UserProfileByName(req.Username)
	if err != nil {
		logrus.Errorf("coreSrv.GetUserInfo occurs error[1]: %s", err)
		return nil, xerror.UnauthorizedAuthNotExist
	}
	follows, followings, err := s.Ds.GetFollowCount(user.ID)
	if err != nil {
		return nil, web.ErrGetFollowCountFailed
	}
	resp := &web.UserInfoResp{
		Email:              maskEmail(req.User.Email),
		ContactVerified:    req.User.ContactVerified(),
		PhoneVerified:      req.User.Phone != "",
		OAuthPhoneRequired: req.User.OAuthSignup,
		HasPassword:        req.User.Password != "",
		Id:                 user.ID,
		Nickname:           user.Nickname,
		Username:           user.Username,
		Status:             user.Status,
		Avatar:             req.User.AvatarURL(),
		IsAdmin:            req.User.HasPermission("user.manage"),
		IsOperator:         req.User.IsOperator,
		IdentityGroups:     req.User.GroupList(),
		Permissions:        req.User.PermissionList(),
		Roles:              req.User.RoleList(),
		Identity:           req.User.DisplayIdentity(),
		CreatedOn:          user.CreatedOn,
		Follows:            follows,
		Followings:         followings,
		TweetsCount:        user.TweetsCount,
	}
	if req.User.Phone != "" {
		resp.Phone = dbr.MaskPhone(req.User.Phone)
	}
	return resp, nil
}

func (s *coreSrv) GetMessages(req *web.GetMessagesReq) (*web.GetMessagesResp, error) {
	viewer := req.User
	if viewer == nil || viewer.Model == nil || viewer.ID <= 0 {
		return nil, xerror.UnauthorizedAuthNotExist
	}
	limit, offset := req.PageSize, (req.Page-1)*req.PageSize
	// Only contact requests are independent of current post and chat access.
	// Rendered notifications can outlive moderation, visibility or follow changes.
	contactRequests := req.Style == cs.StyleMsgRequesting
	var key string
	if contactRequests {
		cached, cacheKey, ok := s.messagesFromCache(req, limit, offset)
		if ok {
			return cached, nil
		}
		key = cacheKey
	}
	messages, totalRows, err := s.Ds.GetMessages(viewer.ID, req.Style, limit, offset)
	if err != nil {
		logrus.Errorf("Ds.GetMessages err: %s", err)
		return nil, web.ErrGetMessagesFailed
	}
	for _, mf := range messages {
		if mf.SenderUserID > 0 {
			if user, err := s.Ds.GetUserByID(mf.SenderUserID); err == nil {
				mf.SenderUser = user.Format()
			}
		}
		if mf.Type == ms.MsgTypeWhisper && mf.ReceiverUserID != viewer.ID {
			if user, err := s.Ds.GetUserByID(mf.ReceiverUserID); err == nil {
				mf.ReceiverUser = user.Format()
			}
		}
		mf.Post, mf.Comment, mf.Reply = nil, nil, nil
		if mf.PostID > 0 && !contactRequests {
			s.prepareMessageContent(viewer, mf)
		}
	}
	if err = s.PrepareMessages(viewer.ID, messages); err != nil {
		logrus.Errorf("prepare messages err: %s", err)
		return nil, web.ErrGetMessagesFailed
	}
	resp := joint.PageRespFrom(messages, req.Page, req.PageSize, totalRows)
	if key != "" {
		base.OnCacheRespEvent(s.wc, key, resp, s.messagesExpire)
	}
	return &web.GetMessagesResp{CachePageResp: joint.CachePageResp{Data: resp}}, nil
}

// Keep the notification even if a referenced object is missing or inaccessible.
// Each child must belong to the visible parent before it can be included.
func (s *coreSrv) prepareMessageContent(viewer *ms.User, msg *ms.MessageFormated) {
	post, err := s.Ds.GetPostByID(msg.PostID)
	if err != nil || post == nil || !matchesMessageTarget(post.Model, msg.PostID) || !s.CanViewTweet(viewer, post) {
		return
	}
	msg.Post, err = s.FormatTweet(post)
	if err != nil || msg.CommentID <= 0 {
		return
	}

	comment, err := s.Ds.GetCommentByID(msg.CommentID)
	if err != nil || comment == nil || !matchesMessageTarget(comment.Model, msg.CommentID) ||
		comment.PostID != post.ID || !canViewMessageComment(viewer, comment.UserID, comment.AuditStatus) {
		return
	}
	msg.Comment = comment.Format()
	if msg.ReplyID <= 0 {
		return
	}

	reply, err := s.Ds.GetCommentReplyByID(msg.ReplyID)
	if err != nil || reply == nil || !matchesMessageTarget(reply.Model, msg.ReplyID) ||
		reply.CommentID != comment.ID || !canViewMessageComment(viewer, reply.UserID, reply.AuditStatus) {
		return
	}
	msg.Reply = reply.Format()
}

func matchesMessageTarget(row *ms.Model, id int64) bool {
	return row != nil && row.ID == id && row.IsDel == 0
}

// Match the comment and reply audit scope in TweetComments.
func canViewMessageComment(viewer *ms.User, authorID int64, status ms.PostAuditT) bool {
	return status == ms.PostAuditApproved || viewer.ID == authorID || viewer.HasPermission("audit.view_all")
}

func (s *coreSrv) ReadMessage(req *web.ReadMessageReq) error {
	message, err := s.Ds.GetMessageByID(req.ID)
	if err != nil {
		return web.ErrReadMessageFailed
	}
	if message.ReceiverUserID != req.Uid {
		return web.ErrNoPermission
	}
	if err = s.Ds.ReadMessage(message); err != nil {
		logrus.Errorf("Ds.ReadMessage err: %s", err)
		return web.ErrReadMessageFailed
	}
	// 缓存处理
	onMessageActionEvent(_messageActionRead, req.Uid)
	return nil
}

func (s *coreSrv) ReadAllMessage(req *web.ReadAllMessageReq) error {
	if err := s.Ds.ReadAllMessage(req.Uid); err != nil {
		logrus.Errorf("coreSrv.Ds.ReadAllMessage err: %s", err)
		return web.ErrReadMessageFailed
	}
	// 缓存处理
	onMessageActionEvent(_messageActionRead, req.Uid)
	return nil
}

func (s *coreSrv) GetCollections(req *web.GetCollectionsReq) (*web.GetCollectionsResp, error) {
	collections, err := s.Ds.GetUserPostCollections(req.UserId, (req.Page-1)*req.PageSize, req.PageSize)
	if err != nil {
		logrus.Errorf("Ds.GetUserPostCollections err: %s", err)
		return nil, web.ErrGetCollectionsFailed
	}
	totalRows, err := s.Ds.GetUserPostCollectionCount(req.UserId)
	if err != nil {
		logrus.Errorf("Ds.GetUserPostCollectionCount err: %s", err)
		return nil, web.ErrGetCollectionsFailed
	}
	var posts []*ms.Post
	for _, collection := range collections {
		posts = append(posts, collection.Post)
	}
	postsFormated, err := s.Ds.MergePosts(posts)
	if err != nil {
		logrus.Errorf("Ds.MergePosts err: %s", err)
		return nil, web.ErrGetCollectionsFailed
	}
	if err = s.PrepareTweets(req.UserId, postsFormated); err != nil {
		logrus.Errorf("get collections prepare tweets err: %s", err)
		return nil, web.ErrGetCollectionsFailed
	}
	resp := joint.PageRespFrom(postsFormated, req.Page, req.PageSize, totalRows)
	return (*web.GetCollectionsResp)(resp), nil
}

func (s *coreSrv) UserPhoneBind(req *web.UserPhoneBindReq) error {
	return contactError(s.Ds.VerifyContactCode(context.Background(), req.User.ID, "phone", req.Phone, req.Captcha))
}

func (s *coreSrv) GetStars(req *web.GetStarsReq) (*web.GetStarsResp, error) {
	stars, totalRows, err := s.Ds.GetUserPostStarsWithCount(req.UserId, req.PageSize, (req.Page-1)*req.PageSize)
	if err != nil {
		logrus.Errorf("Ds.GetUserPostStarsWithCount err: %s", err)
		return nil, web.ErrGetStarsFailed
	}
	var posts []*ms.Post
	for _, star := range stars {
		posts = append(posts, star.Post)
	}
	postsFormated, err := s.Ds.MergePosts(posts)
	if err != nil {
		logrus.Errorf("Ds.MergePosts err: %s", err)
		return nil, web.ErrGetStarsFailed
	}
	if err = s.PrepareTweets(req.UserId, postsFormated); err != nil {
		logrus.Errorf("get stars prepare tweets err: %s", err)
		return nil, web.ErrGetStarsFailed
	}
	resp := joint.PageRespFrom(postsFormated, req.Page, req.PageSize, totalRows)
	return (*web.GetStarsResp)(resp), nil
}

func (s *coreSrv) ChangePassword(req *web.ChangePasswordReq) error {
	// 密码检查
	if err := checkPassword(req.Password); err != nil {
		return err
	}
	// 旧密码校验
	user := req.User
	if !validPassword(user.Password, req.OldPassword) {
		return web.ErrErrorOldPassword
	}
	if s.security == nil {
		return errSecurityUnavailable
	}
	password, salt := encryptPasswordAndSalt(req.Password)
	result := s.security.db.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Table("p_user").
		Where("id = ? AND is_del = 0 AND status = ? AND salt = ? AND password = ?", user.ID, ms.UserStatusNormal, user.Salt, user.Password).
		Updates(map[string]any{"password": password, "salt": salt})
	if result.Error != nil {
		logrus.Error("account password update failed")
		return xerror.ServerError
	}
	if result.RowsAffected != 1 {
		return errSecurityConflict
	}
	return nil
}

func (s *coreSrv) SuggestTags(req *web.SuggestTagsReq) (*web.SuggestTagsResp, error) {
	tags, err := s.Ds.TagsByKeyword(req.Keyword)
	if err != nil {
		logrus.Errorf("Ds.GetTagsByKeyword err: %s", err)
		return nil, xerror.ServerError
	}
	resp := &web.SuggestTagsResp{}
	for _, t := range tags {
		resp.Suggests = append(resp.Suggests, t.Tag)
	}
	return resp, nil
}

func (s *coreSrv) SuggestUsers(req *web.SuggestUsersReq) (*web.SuggestUsersResp, error) {
	users, err := s.Ds.GetUsersByKeyword(req.Keyword)
	if err != nil {
		logrus.Errorf("Ds.GetUsersByKeyword err: %s", err)
		return nil, xerror.ServerError
	}
	resp := &web.SuggestUsersResp{}
	for _, user := range users {
		resp.Suggests = append(resp.Suggests, user.Username)
	}
	return resp, nil
}

func (s *coreSrv) ChangeNickname(req *web.ChangeNicknameReq) error {
	user := req.User
	// OAuth members may submit a nickname for review after phone verification.
	if user == nil || user.OAuthPhonePending() {
		return web.ErrNoPermission
	}
	if err := requireVisibleName(req.Nickname); err != nil {
		return err
	}
	if utf8.RuneCountInString(req.Nickname) < 2 || utf8.RuneCountInString(req.Nickname) > 12 {
		return web.ErrNicknameLengthLimit
	}
	if _, err := s.Ds.SubmitProfileReview(user, ms.ReviewNickname, req.Nickname); err != nil {
		return reviewError(err)
	}
	onChangeUsernameEvent(user.ID, user.Username)
	return nil
}

func (s *coreSrv) ChangeAvatar(req *web.ChangeAvatarReq) (*web.ChangeAvatarResp, error) {
	if err := s.Ds.CheckAttachment(req.Avatar); err != nil {
		logrus.Errorf("Ds.CheckAttachment failed: %s", err)
		return nil, xerror.InvalidParams
	}

	// 待审对象也立即持久化: 防止临时对象过期清理在审核完成前误删头像文件
	if err := s.oss.PersistObject(s.oss.ObjectKey(req.Avatar)); err != nil {
		logrus.Errorf("Ds.ChangeUserAvatar persist object failed: %s", err)
		return nil, xerror.ServerError
	}
	user := req.User
	result, err := s.Ds.SubmitProfileReview(user, ms.ReviewAvatar, s.oss.ObjectKey(req.Avatar))
	if err != nil {
		return nil, reviewError(err)
	}
	if result.Pending {
		onChangeUsernameEvent(user.ID, user.Username)
	} else {
		expireAvatarCaches(user.ID, user.Username)
	}
	return &web.ChangeAvatarResp{Pending: result.Pending}, nil
}

func (s *coreSrv) TweetCollectionStatus(req *web.TweetCollectionStatusReq) (*web.TweetCollectionStatusResp, error) {
	resp := &web.TweetCollectionStatusResp{
		Status: true,
	}
	if _, err := s.Ds.GetUserPostCollection(req.TweetId, req.Uid); err != nil {
		resp.Status = false
		return resp, nil
	}
	return resp, nil
}

func (s *coreSrv) TweetStarStatus(req *web.TweetStarStatusReq) (*web.TweetStarStatusResp, error) {
	resp := &web.TweetStarStatusResp{
		Status: true,
	}
	if _, err := s.Ds.GetUserPostStar(req.TweetId, req.Uid); err != nil {
		resp.Status = false
		return resp, nil
	}
	return resp, nil
}

func (s *coreSrv) messagesFromCache(req *web.GetMessagesReq, limit int, offset int) (res *web.GetMessagesResp, key string, ok bool) {
	key = fmt.Sprintf("%s%d:%s:%d:%d", s.prefixMessages, req.User.ID, req.Style, limit, offset)
	key, data := cache.GetAvatarSnapshot(s.wc, key)
	if len(data) != 0 {
		ok, res = true, &web.GetMessagesResp{
			CachePageResp: joint.CachePageResp{
				JsonResp: data,
			},
		}
	}
	return
}

func newCoreSrv(s *base.DaoServant, oss core.ObjectStorageService, wc core.WebCache, security *accountSecurity) *coreSrv {
	var messagesExpire int64
	if cs := conf.CacheSetting; cs != nil {
		messagesExpire = cs.MessagesExpire
	}
	gate, err := postcaptcha.Default()
	if err != nil {
		logrus.Fatalf("Invalid publishing CAPTCHA configuration: %s", err)
	}
	return &coreSrv{
		captcha:        gate,
		security:       security,
		DaoServant:     s,
		oss:            oss,
		wc:             wc,
		messagesExpire: messagesExpire,
		prefixMessages: conf.PrefixMessages,
	}
}
