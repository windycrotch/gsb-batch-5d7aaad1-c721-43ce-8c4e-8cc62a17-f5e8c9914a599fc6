package main

import (
	"context"
	"log"
	"sync"
	"toktik/constant/biz"
	"toktik/constant/config"
	"toktik/kitex_gen/douyin/relation"
	"toktik/kitex_gen/douyin/user"
	"toktik/kitex_gen/douyin/user/userservice"
	"toktik/logging"
	"toktik/repo"
	"toktik/repo/model"

	"github.com/kitex-contrib/obs-opentelemetry/tracing"

	"github.com/cloudwego/kitex/client"
	consul "github.com/kitex-contrib/registry-consul"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm/clause"
)

var UserClient userservice.Client

func init() {
	r, err := consul.NewConsulResolver(config.EnvConfig.CONSUL_ADDR)
	if err != nil {
		log.Fatal(err)
	}
	UserClient, err = userservice.NewClient(
		config.UserServiceName,
		client.WithResolver(r),
		client.WithSuite(tracing.NewClientSuite()),
	)
	if err != nil {
		log.Fatal(err)
	}
}
func removeDups(elements []*uint32) (nodups []*uint32) {
	encountered := make(map[uint32]bool)
	for _, element := range elements {
		if !encountered[*element] {
			nodups = append(nodups, element)
			encountered[*element] = true
		}
	}
	return
}

func intersection(s1, s2 []*uint32) (inter []*uint32) {
	hash := make(map[uint32]bool)
	for _, e := range s1 {
		hash[*e] = true
	}
	for _, e := range s2 {
		// If elements present in the hashmap then append intersection list.
		if hash[*e] {
			inter = append(inter, e)
		}
	}
	//Remove dups from slice.
	inter = removeDups(inter)
	return
}

// dedupeUserIds returns the distinct non-nil user ids from userIds, keeping
// the first-seen order. Relation tables may contain legacy duplicate rows, so
// ids are de-duplicated before any user-service call is made.
func dedupeUserIds(userIds []*uint32) []uint32 {
	seen := make(map[uint32]struct{}, len(userIds))
	distinct := make([]uint32, 0, len(userIds))
	for _, v := range userIds {
		if v == nil {
			continue
		}
		id := *v
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		distinct = append(distinct, id)
	}
	return distinct
}

// dedupeUsers drops nil entries and users sharing the same Id, preserving
// first-seen order. It is the last line of defense so that every list query
// returns each user at most once and never contains an empty user slot.
func dedupeUsers(users []*user.User) []*user.User {
	seen := make(map[uint32]struct{}, len(users))
	distinct := make([]*user.User, 0, len(users))
	for _, u := range users {
		if u == nil {
			continue
		}
		if _, ok := seen[u.Id]; ok {
			continue
		}
		seen[u.Id] = struct{}{}
		distinct = append(distinct, u)
	}
	return distinct
}

// appendChatGPTUser makes sure the built-in ChatGPT user (Id == 0) is present
// exactly once in the friend list. A ChatGPT-like user returned by the user
// service is replaced by the canonical built-in entry so de-duplication can
// neither drop nor duplicate it.
func appendChatGPTUser(users []*user.User) []*user.User {
	result := make([]*user.User, 0, len(users)+1)
	seen := make(map[uint32]struct{}, len(users)+1)
	chatGPTAdded := false
	for _, u := range users {
		if u == nil {
			continue
		}
		if u.Id == biz.ChatGPTUser.Id {
			if chatGPTAdded {
				continue
			}
			chatGPTAdded = true
			seen[biz.ChatGPTUser.Id] = struct{}{}
			result = append(result, biz.ChatGPTUser)
			continue
		}
		if _, ok := seen[u.Id]; ok {
			continue
		}
		seen[u.Id] = struct{}{}
		result = append(result, u)
	}
	if !chatGPTAdded {
		result = append(result, biz.ChatGPTUser)
	}
	return result
}

func queryUsers(
	ctx context.Context,
	logger *logrus.Entry,
	actorId uint32,
	userIds []*uint32,
) (respUserList []*user.User) {
	distinctIds := dedupeUserIds(userIds)

	var wg sync.WaitGroup
	results := make([]*user.User, len(distinctIds))
	for i, id := range distinctIds {
		wg.Add(1)
		go func(i int, id uint32) {
			defer wg.Done()
			userResponse, localErr := UserClient.GetUser(ctx, &user.UserRequest{
				UserId:  id,
				ActorId: actorId,
			})
			if localErr != nil || userResponse == nil || userResponse.StatusCode != biz.OkStatusCode || userResponse.User == nil {
				logger.WithFields(logrus.Fields{
					"actor_id": actorId,
					"user_id":  id,
					"cause":    localErr,
				}).Warning("failed to get user info, skip this user in list")
				return
			}
			results[i] = userResponse.User
		}(i, id)
	}
	wg.Wait()

	// Failed lookups leave nil slots in results; compact them away and
	// de-duplicate by user id before handing the list to the caller.
	return dedupeUsers(results)
}

// RelationServiceImpl implements the last service interface defined in the IDL.
type RelationServiceImpl struct{}

// GetFollowList implements the RelationServiceImpl interface.
func (s *RelationServiceImpl) GetFollowList(ctx context.Context, req *relation.FollowListRequest) (resp *relation.FollowListResponse, err error) {
	logger := logging.Logger.WithFields(logrus.Fields{
		"actor_id": req.ActorId,
		"user_id":  req.UserId,
		"function": "GetFollowList",
	})
	logger.Debug("Process start")

	r := repo.Q.Relation
	relationModels, err := r.Where(r.UserId.Eq(req.UserId)).Find()
	if err != nil {
		resp = &relation.FollowListResponse{
			StatusCode: biz.UnableToQueryFollowList,
			StatusMsg:  biz.InternalServerErrorStatusMsg,
			UserList:   nil,
		}
		return
	}

	userIds := make([]*uint32, len(relationModels))
	for i, m := range relationModels {
		userIds[i] = &m.TargetId
	}
	userList := queryUsers(ctx, logger, req.ActorId, userIds)

	logger.WithFields(logrus.Fields{
		"response": resp,
	}).Debug("all process done, ready to launch response")
	resp = &relation.FollowListResponse{
		StatusCode: biz.OkStatusCode,
		StatusMsg:  biz.OkStatusMsg,
		UserList:   userList,
	}
	return
}

// GetFollowerList implements the RelationServiceImpl interface.
func (s *RelationServiceImpl) GetFollowerList(ctx context.Context, req *relation.FollowerListRequest) (resp *relation.FollowerListResponse, err error) {
	methodFields := logrus.Fields{
		"actor_id": req.ActorId,
		"user_id":  req.UserId,
		"function": "GetFollowerList",
	}
	logger := logging.Logger.WithFields(methodFields)
	logger.Debug("Process start")

	r := repo.Q.Relation
	relationModels, err := r.Where(r.TargetId.Eq(req.UserId)).Find()
	if err != nil {
		resp = &relation.FollowerListResponse{
			StatusCode: biz.UnableToQueryFollowerList,
			StatusMsg:  biz.InternalServerErrorStatusMsg,
			UserList:   nil,
		}
		return
	}

	userIds := make([]*uint32, len(relationModels))
	for i, m := range relationModels {
		userIds[i] = &m.UserId
	}
	userList := queryUsers(ctx, logger, req.ActorId, userIds)

	logger.WithFields(logrus.Fields{
		"response": resp,
	}).Debug("all process done, ready to launch response")
	resp = &relation.FollowerListResponse{
		StatusCode: biz.OkStatusCode,
		StatusMsg:  biz.OkStatusMsg,
		UserList:   userList,
	}
	return
}

// GetFriendList implements the RelationServiceImpl interface.
func (s *RelationServiceImpl) GetFriendList(ctx context.Context, req *relation.FriendListRequest) (resp *relation.FriendListResponse, err error) {
	logger := logging.Logger.WithFields(logrus.Fields{
		"actor_id": req.ActorId,
		"user_id":  req.UserId,
		"function": "GetFriendList",
	})
	logger.Debug("Process start")

	r := repo.Q.Relation

	// Get all people followed current user
	followerModels, err := r.Where(r.TargetId.Eq(req.UserId)).Find()
	if err != nil {
		resp = &relation.FriendListResponse{
			StatusCode: biz.UnableToQueryFollowerList,
			StatusMsg:  biz.InternalServerErrorStatusMsg,
			UserList:   nil,
		}
		return
	}

	// Get all people current user following to
	followModels, err := r.Where(r.UserId.Eq(req.UserId)).Find()
	if err != nil {
		resp = &relation.FriendListResponse{
			StatusCode: biz.UnableToQueryFollowList,
			StatusMsg:  biz.InternalServerErrorStatusMsg,
			UserList:   nil,
		}
		return
	}

	// A friend is a mutual follow: the current user follows the other user
	// and the other user also follows the current user. Build the mutual id
	// set directly so legacy duplicate relation rows cannot produce duplicate
	// ids here.
	followerIdSet := make(map[uint32]struct{}, len(followerModels))
	for _, followerModel := range followerModels {
		followerIdSet[followerModel.UserId] = struct{}{}
	}

	var friendIds []*uint32
	seenFriend := make(map[uint32]struct{})
	for _, followModel := range followModels {
		targetId := followModel.TargetId
		if _, mutual := followerIdSet[targetId]; !mutual {
			continue
		}
		if _, dup := seenFriend[targetId]; dup {
			continue
		}
		seenFriend[targetId] = struct{}{}
		id := targetId
		friendIds = append(friendIds, &id)
	}

	// queryUsers already de-duplicates ids/users and omits users whose query
	// failed (no nil slots). The built-in ChatGPT user is appended exactly
	// once and survives de-duplication.
	userList := queryUsers(ctx, logger, req.ActorId, friendIds)
	userList = appendChatGPTUser(userList)

	resp = &relation.FriendListResponse{
		StatusCode: biz.OkStatusCode,
		StatusMsg:  biz.OkStatusMsg,
		UserList:   userList,
	}

	logger.WithFields(logrus.Fields{
		"response": resp,
	}).Debug("all process done, ready to launch response")
	return
}

// Follow implements the RelationServiceImpl interface.
func (s *RelationServiceImpl) Follow(ctx context.Context, req *relation.RelationActionRequest) (resp *relation.RelationActionResponse, err error) {
	logger := logging.Logger.WithFields(logrus.Fields{
		"actor_id": req.ActorId,
		"user_id":  req.UserId,
		"function": "RelationAction",
	})
	logger.Debug("Process start")

	if req.UserId == req.ActorId {
		resp = &relation.RelationActionResponse{
			StatusCode: biz.InvalidToUserId,
			StatusMsg:  "无法关注你自己！",
		}
		return
	}

	relationModel := &model.Relation{
		UserId:   req.ActorId,
		TargetId: req.UserId,
	}

	// make sure target id exists
	userResponse, err := UserClient.GetUser(ctx, &user.UserRequest{
		UserId:  req.UserId,
		ActorId: req.ActorId,
	})
	if err != nil || userResponse == nil || userResponse.StatusCode != biz.OkStatusCode || userResponse.User == nil {
		logger.WithError(err).WithField("target_user_id", req.UserId).Warning("failed to verify target user")
		resp = &relation.RelationActionResponse{
			StatusCode: biz.UserNotFound,
			StatusMsg:  "目标用户不存在！",
		}
		return
	}
	r := repo.Q.Relation

	// Idempotent follow. The relations table carries a unique index on
	// (user_id, target_id); the upsert makes repeated follows (including
	// concurrent ones) collapse onto a single row instead of inserting
	// duplicates. A conflict also revives a row that was soft-deleted, so the
	// pair always ends up with exactly one effective relation. A duplicate
	// follow is reported as success.
	err = r.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "user_id"}, {Name: "target_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"updated_at",
			"deleted_at",
		}),
	}).Create(relationModel)
	if err != nil {
		logger.WithError(err).WithFields(logrus.Fields{
			"actor_id": req.ActorId,
			"user_id":  req.UserId,
		}).Error("failed to upsert relation")
		resp = &relation.RelationActionResponse{
			StatusCode: biz.SQLQueryErrorStatusCode,
			StatusMsg:  biz.InternalServerErrorStatusMsg,
		}
		return
	}
	logger.WithFields(logrus.Fields{
		"entry": relationModel,
	}).Debug("upsert relation")

	resp = &relation.RelationActionResponse{
		StatusCode: biz.OkStatusCode,
		StatusMsg:  biz.OkStatusMsg,
	}

	logger.WithFields(logrus.Fields{
		"response": resp,
	}).Debug("all process done, ready to launch response")
	return
}

// Unfollow implements the RelationServiceImpl interface.
func (s *RelationServiceImpl) Unfollow(ctx context.Context, req *relation.RelationActionRequest) (resp *relation.RelationActionResponse, err error) {
	logger := logging.Logger.WithFields(logrus.Fields{
		"actor_id": req.ActorId,
		"user_id":  req.UserId,
		"function": "RelationAction",
	})
	logger.Debug("Process start")
	if req.ActorId == req.UserId {
		resp = &relation.RelationActionResponse{
			StatusCode: biz.InvalidToUserId,
			StatusMsg:  biz.BadRequestStatusMsg,
		}
		return
	}

	r := repo.Q.Relation

	// Idempotent unfollow. A single conditional hard-delete removes every row
	// for the pair, including legacy duplicate records (and rows hidden by a
	// soft-delete scope). Deleting zero rows because the user was not followed
	// is a successful no-op with no side effects; the call always reports
	// success unless the database itself fails.
	result, err := r.WithContext(ctx).
		Unscoped().
		Where(r.UserId.Eq(req.ActorId), r.TargetId.Eq(req.UserId)).
		Delete()
	if err != nil {
		logger.WithError(err).WithFields(logrus.Fields{
			"actor_id": req.ActorId,
			"user_id":  req.UserId,
		}).Error("failed to delete relation")

		resp = &relation.RelationActionResponse{
			StatusCode: biz.UnableToDeleteRelation,
			StatusMsg:  biz.InternalServerErrorStatusMsg,
		}
		return
	}

	logger.WithFields(logrus.Fields{
		"actor_id":      req.ActorId,
		"user_id":       req.UserId,
		"rows_affected": result.RowsAffected,
	}).Debug("deleted relation entries")

	resp = &relation.RelationActionResponse{
		StatusCode: biz.OkStatusCode,
		StatusMsg:  biz.OkStatusMsg,
	}
	return
}

// CountFollowList implements the RelationServiceImpl interface.
func (s *RelationServiceImpl) CountFollowList(ctx context.Context, req *relation.CountFollowListRequest) (resp *relation.CountFollowListResponse, err error) {
	methodFields := logrus.Fields{
		"user_id":  req.UserId,
		"function": "CountFollowList",
	}
	logger := logging.Logger.WithFields(methodFields)
	logger.Debug("Process start")

	r := repo.Q.Relation
	count, err := r.WithContext(ctx).Where(r.UserId.Eq(req.UserId)).Count()
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user_id": req.UserId,
			"err":     err,
		}).Debug("failed to count follow list")

		resp = &relation.CountFollowListResponse{
			StatusCode: biz.UnableToQueryFollowList,
			StatusMsg:  biz.InternalServerErrorStatusMsg,
		}
		return
	}

	return &relation.CountFollowListResponse{
		StatusCode: biz.OkStatusCode,
		StatusMsg:  biz.OkStatusMsg,
		Count:      uint32(count),
	}, nil
}

// CountFollowerList implements the RelationServiceImpl interface.
func (s *RelationServiceImpl) CountFollowerList(ctx context.Context, req *relation.CountFollowerListRequest) (resp *relation.CountFollowerListResponse, err error) {
	methodFields := logrus.Fields{
		"user_id":  req.UserId,
		"function": "CountFollowerList",
	}
	logger := logging.Logger.WithFields(methodFields)
	logger.Debug("Process start")

	r := repo.Q.Relation
	count, err := r.WithContext(ctx).Where(r.TargetId.Eq(req.UserId)).Count()
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user_id": req.UserId,
			"err":     err,
		}).Debug("failed to count follower list")

		resp = &relation.CountFollowerListResponse{
			StatusCode: biz.UnableToQueryFollowerList,
			StatusMsg:  biz.InternalServerErrorStatusMsg,
		}
		return
	}

	return &relation.CountFollowerListResponse{
		StatusCode: biz.OkStatusCode,
		StatusMsg:  biz.OkStatusMsg,
		Count:      uint32(count),
	}, nil
}

// IsFollow implements the RelationServiceImpl interface.
func (s *RelationServiceImpl) IsFollow(ctx context.Context, req *relation.IsFollowRequest) (resp *relation.IsFollowResponse, err error) {
	methodFields := logrus.Fields{
		"user_id":  req.UserId,
		"function": "IsFollow",
	}
	logger := logging.Logger.WithFields(methodFields)
	logger.Debug("Process start")

	r := repo.Q.Relation
	count, err := r.WithContext(ctx).Where(r.UserId.Eq(req.ActorId), r.TargetId.Eq(req.UserId)).Count()
	if err != nil {
		logger.WithFields(map[string]interface{}{
			"user_id": req.UserId,
			"err":     err,
		}).Debug("failed to count follower list")

		resp = &relation.IsFollowResponse{
			Result: false,
		}
		return
	}

	return &relation.IsFollowResponse{
		Result: count > 0,
	}, nil

}
