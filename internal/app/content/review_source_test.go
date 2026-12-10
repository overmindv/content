package content

import (
	"strings"
	"testing"

	"github.com/overmindv/content/internal/config"
	"github.com/overmindv/content/internal/pkg/service/external"
	contentpb "github.com/overmindv/content/pkg/api/content"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestContentRPCDoesNotAcceptReviewCandidates(t *testing.T) {
	t.Parallel()
	service := contentpb.File_api_content_content_proto.Services().ByName("ContentService")
	if service == nil {
		t.Fatal("Content service descriptor missing")
	}
	seen := make(map[protoreflect.FullName]bool)
	var check func(protoreflect.MessageDescriptor)
	check = func(message protoreflect.MessageDescriptor) {
		if seen[message.FullName()] {
			return
		}
		seen[message.FullName()] = true
		for i := 0; i < message.Fields().Len(); i++ {
			field := message.Fields().Get(i)
			switch string(field.Name()) {
			case "reviewer_id", "candidate_ids", "ranked_candidate_ids", "eligible_assignee_ids", "assignee_ids", "assignments":
				t.Error("user request exposes reviewer assignment", message.FullName(), field.Name())
			}
			if field.Message() != nil {
				check(field.Message())
			}
		}
	}
	for i := 0; i < service.Methods().Len(); i++ {
		method := service.Methods().Get(i)
		if strings.Contains(strings.ToLower(string(method.Name())), "assignreview") {
			t.Error("user service exposes reviewer assignment")
		}
		check(method.Input())
	}
}

func TestReviewCandidateSourceConfig(t *testing.T) {
	t.Parallel()

	const endpoint = "https://review-source.example.org"
	const token = "fixture-review-source-service-token"
	conf := config.Config{}
	if source, err := reviewCandidateSource(conf, nil); err != nil || source != nil {
		t.Error("empty config must not enable review checks", err)
	}
	conf.ReviewCandidates.URL = endpoint
	if _, err := reviewCandidateSource(conf, nil); err == nil {
		t.Error("URL alone enabled review checks")
	}
	conf.ReviewCandidates.Token = token
	conf.MediaToken = token
	if _, err := reviewCandidateSource(conf, nil); err == nil {
		t.Error("review source must not reuse the Media token")
	}
	conf.MediaToken = ""
	if source, err := reviewCandidateSource(conf, nil); err != nil || source == nil {
		t.Error("valid source was rejected", err)
	}
}

func TestSeparateReviewCandidateSourceConfig(t *testing.T) {
	t.Parallel()

	const usersToken = "fixture-content-users-grants-token"
	cfg := config.Config{
		ReviewCandidates: config.ReviewCandidatesConfig{
			Users: config.ReviewEndpointConfig{
				URL:   "https://users.example.test",
				Token: usersToken,
			},
		},
	}
	topics, err := external.NewTopicClient("https://entities.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = reviewCandidateSource(cfg, topics); err == nil {
		t.Error("enabled separate sources without Ratings")
	}
	cfg.ReviewCandidates.Ratings = config.ReviewEndpointConfig{
		URL:   "https://ratings.example.test",
		Token: "fixture-content-ratings-read-token",
	}
	if _, err = reviewCandidateSource(cfg, nil); err == nil {
		t.Error("enabled separate sources without topic verification")
	}
	if source, sourceErr := reviewCandidateSource(cfg, topics); sourceErr != nil || source == nil {
		t.Error("valid source configuration was rejected", sourceErr)
	}
	cfg.GRPC.CatalogToken = usersToken
	if _, err = reviewCandidateSource(cfg, topics); err == nil {
		t.Error("accepted reuse of catalog credentials")
	}
	cfg.GRPC.CatalogToken = ""
	cfg.ReviewCandidates.URL = "https://combined.example.test"
	if _, err = reviewCandidateSource(cfg, topics); err == nil {
		t.Error("accepted both source modes")
	}
}
